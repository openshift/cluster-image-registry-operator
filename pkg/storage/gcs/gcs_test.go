package gcs

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configv1 "github.com/openshift/api/config/v1"
	imageregistryv1 "github.com/openshift/api/imageregistry/v1"
	operatorapi "github.com/openshift/api/operator/v1"

	cirofake "github.com/openshift/cluster-image-registry-operator/pkg/client/fake"
	"github.com/openshift/cluster-image-registry-operator/pkg/defaults"
	"github.com/openshift/cluster-image-registry-operator/pkg/storage/util"
)

// tripper is injected on gcs client to simulate api responses.
type tripper struct {
	req            int
	responseCodes  []int
	responseBodies []string
}

func (r *tripper) RoundTrip(req *http.Request) (*http.Response, error) {
	defer func() {
		r.req++
	}()
	return &http.Response{
		StatusCode: r.responseCodes[r.req],
		Body:       io.NopCloser(bytes.NewBufferString(r.responseBodies[r.req])),
	}, nil
}

func (r *tripper) AddResponse(code int, body string) {
	r.responseCodes = append(r.responseCodes, code)
	r.responseBodies = append(r.responseBodies, body)
}

// errorTripper is injected on gcs client to simulate transport-level failures
// that never produce an HTTP response.
type errorTripper struct {
	err error
}

func (e *errorTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, e.err
}

func TestStorageManagementState(t *testing.T) {
	accountConfigJSON, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     "project-id",
		"private_key_id": "key-id",
		"private_key":    testPrivateKey,
		"client_email":   "service-account-email",
		"client_id":      "client-id",
		"token_uri":      "https://oauth2.googleapis.com/token",
	})
	if err != nil {
		t.Fatalf("error marshalling config json: %v", err)
	}

	builder := cirofake.NewFixturesBuilder()
	builder.AddInfraConfig(&configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Status: configv1.InfrastructureStatus{
			PlatformStatus: &configv1.PlatformStatus{
				Type: configv1.GCPPlatformType,
				GCP:  &configv1.GCPPlatformStatus{},
			},
		},
	})
	builder.AddSecrets(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      defaults.CloudCredentialsName,
			Namespace: defaults.ImageRegistryOperatorNamespace,
		},
		Data: map[string][]byte{
			"service_account.json": accountConfigJSON,
		},
	})
	listers := builder.BuildListers()

	for _, tt := range []struct {
		name                    string
		config                  *imageregistryv1.Config
		expectedManagementState string
		responseCodes           []int
		responseBodies          []string
		err                     string
	}{
		{
			name:                    "bootstrap",
			expectedManagementState: imageregistryv1.StorageManagementStateManaged,
			config: &imageregistryv1.Config{
				Spec: imageregistryv1.ImageRegistrySpec{
					Storage: imageregistryv1.ImageRegistryConfigStorage{
						GCS: &imageregistryv1.ImageRegistryConfigStorageGCS{},
					},
				},
			},
		},
		{
			name:                    "user manually set the bucket (bucket exists)",
			expectedManagementState: imageregistryv1.StorageManagementStateUnmanaged,
			config: &imageregistryv1.Config{
				Spec: imageregistryv1.ImageRegistrySpec{
					Storage: imageregistryv1.ImageRegistryConfigStorage{
						GCS: &imageregistryv1.ImageRegistryConfigStorageGCS{
							Bucket: "abucket",
						},
					},
				},
			},
		},
		{
			name:                    "user manually set the bucket (bucket doesn't exist)",
			expectedManagementState: imageregistryv1.StorageManagementStateManaged,
			config: &imageregistryv1.Config{
				Spec: imageregistryv1.ImageRegistrySpec{
					Storage: imageregistryv1.ImageRegistryConfigStorage{
						GCS: &imageregistryv1.ImageRegistryConfigStorageGCS{
							Bucket: "another-bucket",
						},
					},
				},
			},
			responseCodes:  []int{http.StatusNotFound, http.StatusOK},
			responseBodies: []string{`{"error":{"code":404}}`, `{}`},
		},
		{
			name: "unexpected api error (management state unset)",
			err:  "got HTTP response code 424 with body",
			config: &imageregistryv1.Config{
				Spec: imageregistryv1.ImageRegistrySpec{
					Storage: imageregistryv1.ImageRegistryConfigStorage{
						GCS: &imageregistryv1.ImageRegistryConfigStorageGCS{
							Bucket: "yet-another-bucket",
						},
					},
				},
			},
			responseCodes:  []int{http.StatusFailedDependency},
			responseBodies: []string{`<!--?`},
		},
		{
			name:                    "unexpected api error (management state set)",
			err:                     "got HTTP response code 424 with body",
			expectedManagementState: "foo",
			config: &imageregistryv1.Config{
				Spec: imageregistryv1.ImageRegistrySpec{
					Storage: imageregistryv1.ImageRegistryConfigStorage{
						ManagementState: "foo",
						GCS: &imageregistryv1.ImageRegistryConfigStorageGCS{
							Bucket: "bucket-the-return",
						},
					},
				},
			},
			responseCodes:  []int{http.StatusFailedDependency},
			responseBodies: []string{`<!--?`},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rt := &tripper{}
			if len(tt.responseCodes) == 0 {
				rt.AddResponse(http.StatusOK, "{}")
			} else {
				for i, code := range tt.responseCodes {
					rt.AddResponse(code, tt.responseBodies[i])
				}
			}

			drv := NewDriver(context.Background(), tt.config.Spec.Storage.GCS, &listers.StorageListers)
			drv.httpClient = &http.Client{Transport: rt}

			if err := drv.CreateStorage(tt.config); err != nil {
				if len(tt.err) == 0 {
					t.Errorf("unexpected error: %v", err)
				} else if !strings.Contains(err.Error(), tt.err) {
					t.Errorf(
						"expected error to be %q, %v received instead",
						tt.err,
						err,
					)
				}
			}

			if tt.config.Spec.Storage.ManagementState != tt.expectedManagementState {
				t.Errorf(
					"expecting state to be %q, %q instead",
					tt.expectedManagementState,
					tt.config.Spec.Storage.ManagementState,
				)
			}
		})
	}
}

func TestCreateStorageDeterministicNaming(t *testing.T) {
	infraName := "test-cluster-abc12"
	region := "us-east1"
	expectedBucket := infraName + "-" + defaults.ImageRegistryName + "-" + region
	ownedLabelKey := fmt.Sprintf("kubernetes-io-cluster-%s", infraName)

	accountConfigJSON, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     "project-id",
		"private_key_id": "key-id",
		"private_key":    testPrivateKey,
		"client_email":   "service-account-email",
		"client_id":      "client-id",
		"token_uri":      "https://oauth2.googleapis.com/token",
	})
	if err != nil {
		t.Fatalf("error marshalling config json: %v", err)
	}

	builder := cirofake.NewFixturesBuilder()
	builder.AddInfraConfig(&configv1.Infrastructure{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cluster",
		},
		Status: configv1.InfrastructureStatus{
			InfrastructureName: infraName,
			PlatformStatus: &configv1.PlatformStatus{
				Type: configv1.GCPPlatformType,
				GCP:  &configv1.GCPPlatformStatus{Region: region},
			},
		},
	})
	builder.AddSecrets(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      defaults.CloudCredentialsName,
			Namespace: defaults.ImageRegistryOperatorNamespace,
		},
		Data: map[string][]byte{
			"service_account.json": accountConfigJSON,
		},
	})
	listers := builder.BuildListers()

	conflictBody := `{"error":{"code":409,"message":"Your previous request to create the named bucket succeeded and you already own it."}}`

	kmsKey := "projects/test-project/locations/us-east1/keyRings/test-ring/cryptoKeys/test-key"

	for _, tt := range []struct {
		name          string
		bucket        string
		keyID         string
		codes         []int
		bodies        []string
		transport     http.RoundTripper
		wantErr       string
		wantBucket    string
		wantCond      *operatorapi.OperatorCondition
		wantEncrypted *operatorapi.OperatorCondition
	}{
		{
			name:       "When bucket name is empty, it should generate a deterministic name and create the bucket",
			bucket:     "",
			codes:      []int{http.StatusOK},
			bodies:     []string{`{}`},
			wantBucket: expectedBucket,
			wantCond:   &operatorapi.OperatorCondition{Type: defaults.StorageExists, Status: operatorapi.ConditionTrue, Reason: "Creation Successful"},
		},
		{
			name:   "When bucket already exists and is owned by this cluster, it should reuse it without error",
			bucket: "",
			codes:  []int{http.StatusConflict, http.StatusOK},
			bodies: []string{
				conflictBody,
				fmt.Sprintf(`{"name":%q,"labels":{%q:"owned"}}`, expectedBucket, ownedLabelKey),
			},
			wantBucket: expectedBucket,
			wantCond:   &operatorapi.OperatorCondition{Type: defaults.StorageExists, Status: operatorapi.ConditionTrue, Reason: "Creation Successful"},
		},
		{
			name:          "When a bucket is created with a KMS key, it should report encryption as successful",
			bucket:        "",
			keyID:         kmsKey,
			codes:         []int{http.StatusOK},
			bodies:        []string{`{}`},
			wantBucket:    expectedBucket,
			wantCond:      &operatorapi.OperatorCondition{Type: defaults.StorageExists, Status: operatorapi.ConditionTrue, Reason: "Creation Successful"},
			wantEncrypted: &operatorapi.OperatorCondition{Type: defaults.StorageEncrypted, Status: operatorapi.ConditionTrue, Reason: "Encryption Successful"},
		},
		{
			name:   "When a bucket is reused and is encrypted with the configured KMS key, it should report encryption as successful",
			bucket: "",
			keyID:  kmsKey,
			codes:  []int{http.StatusConflict, http.StatusOK},
			bodies: []string{
				conflictBody,
				fmt.Sprintf(`{"name":%q,"labels":{%q:"owned"},"encryption":{"defaultKmsKeyName":%q}}`, expectedBucket, ownedLabelKey, kmsKey),
			},
			wantBucket:    expectedBucket,
			wantCond:      &operatorapi.OperatorCondition{Type: defaults.StorageExists, Status: operatorapi.ConditionTrue, Reason: "Creation Successful"},
			wantEncrypted: &operatorapi.OperatorCondition{Type: defaults.StorageEncrypted, Status: operatorapi.ConditionTrue, Reason: "Encryption Successful"},
		},
		{
			name:   "When a bucket is reused but is not encrypted with the configured KMS key, it should report an encryption mismatch",
			bucket: "",
			keyID:  kmsKey,
			codes:  []int{http.StatusConflict, http.StatusOK},
			bodies: []string{
				conflictBody,
				fmt.Sprintf(`{"name":%q,"labels":{%q:"owned"},"encryption":{"defaultKmsKeyName":%q}}`, expectedBucket, ownedLabelKey, kmsKey+"-old"),
			},
			wantBucket:    expectedBucket,
			wantCond:      &operatorapi.OperatorCondition{Type: defaults.StorageExists, Status: operatorapi.ConditionTrue, Reason: "Creation Successful"},
			wantEncrypted: &operatorapi.OperatorCondition{Type: defaults.StorageEncrypted, Status: operatorapi.ConditionFalse, Reason: "Encryption Key Mismatch"},
		},
		{
			name:   "When bucket exists but is owned by someone else, it should fail with an error",
			bucket: "",
			codes:  []int{http.StatusConflict, http.StatusOK},
			bodies: []string{
				conflictBody,
				fmt.Sprintf(`{"name":%q,"labels":{"owner":"someone-else"}}`, expectedBucket),
			},
			wantErr:  "exists but is not owned by this cluster",
			wantCond: &operatorapi.OperatorCondition{Type: defaults.StorageExists, Status: operatorapi.ConditionFalse, Reason: "Unable to Access Bucket"},
		},
		{
			name:   "When bucket exists but is not readable, it should fail with an error",
			bucket: "",
			codes:  []int{http.StatusConflict, http.StatusForbidden},
			bodies: []string{
				conflictBody,
				`{"error":{"code":403,"message":"The caller does not have permission"}}`,
			},
			wantErr:  "exists but is not owned by this cluster",
			wantCond: &operatorapi.OperatorCondition{Type: defaults.StorageExists, Status: operatorapi.ConditionFalse, Reason: "Unable to Access Bucket"},
		},
		{
			name:   "When bucket no longer exists after the create conflict, it should fail with an error",
			bucket: "",
			codes:  []int{http.StatusConflict, http.StatusNotFound},
			bodies: []string{
				conflictBody,
				`{"error":{"code":404,"message":"Not Found"}}`,
			},
			wantErr:  "exists but is not owned by this cluster",
			wantCond: &operatorapi.OperatorCondition{Type: defaults.StorageExists, Status: operatorapi.ConditionFalse, Reason: "Unable to Access Bucket"},
		},
		{
			name:   "When bucket ownership cannot be determined, it should fail with an unknown condition",
			bucket: "",
			codes:  []int{http.StatusConflict, http.StatusBadRequest},
			bodies: []string{
				conflictBody,
				`{"error":{"code":400,"message":"Invalid argument"}}`,
			},
			wantErr:  "Error 400",
			wantCond: &operatorapi.OperatorCondition{Type: defaults.StorageExists, Status: operatorapi.ConditionUnknown, Reason: "Unable to Check Bucket Ownership"},
		},
		{
			name:      "When the storage API is unreachable, it should fail with a storage does not exist condition",
			bucket:    "",
			transport: &errorTripper{err: fmt.Errorf("transport failure")},
			wantErr:   "transport failure",
			wantCond:  &operatorapi.OperatorCondition{Type: defaults.StorageExists, Status: operatorapi.ConditionFalse, Reason: "Unknown Error Occurred"},
		},
		{
			name:       "When bucket name is pre-configured, it should use the configured name",
			bucket:     "my-custom-bucket",
			codes:      []int{http.StatusOK},
			bodies:     []string{`{}`},
			wantBucket: "my-custom-bucket",
			wantCond:   &operatorapi.OperatorCondition{Type: defaults.StorageExists, Status: operatorapi.ConditionTrue, Reason: "GCS Bucket Exists"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rt := &tripper{}
			for i, code := range tt.codes {
				rt.AddResponse(code, tt.bodies[i])
			}
			transport := http.RoundTripper(rt)
			if tt.transport != nil {
				transport = tt.transport
			}

			config := &imageregistryv1.Config{
				Spec: imageregistryv1.ImageRegistrySpec{
					Storage: imageregistryv1.ImageRegistryConfigStorage{
						GCS: &imageregistryv1.ImageRegistryConfigStorageGCS{
							Bucket: tt.bucket,
							Region: region,
							KeyID:  tt.keyID,
						},
					},
				},
			}

			drv := NewDriver(context.Background(), config.Spec.Storage.GCS, &listers.StorageListers)
			drv.httpClient = &http.Client{Transport: transport}

			err := drv.CreateStorage(config)

			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected an error but got nil")
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("expected error containing %q, got %q", tt.wantErr, err.Error())
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if tt.wantCond != nil {
				cond := util.FetchCondition(config, tt.wantCond.Type)
				if cond.Status != tt.wantCond.Status || cond.Reason != tt.wantCond.Reason {
					t.Errorf("expected condition %q status=%q reason=%q, got status=%q reason=%q (message=%q)",
						tt.wantCond.Type, tt.wantCond.Status, tt.wantCond.Reason, cond.Status, cond.Reason, cond.Message)
				}
			}

			if tt.wantEncrypted != nil {
				cond := util.FetchCondition(config, tt.wantEncrypted.Type)
				if cond.Status != tt.wantEncrypted.Status || cond.Reason != tt.wantEncrypted.Reason {
					t.Errorf("expected condition %q status=%q reason=%q, got status=%q reason=%q (message=%q)",
						tt.wantEncrypted.Type, tt.wantEncrypted.Status, tt.wantEncrypted.Reason, cond.Status, cond.Reason, cond.Message)
				}
			}

			if tt.wantErr != "" {
				// The controller persists spec changes made during a failed
				// round, so a failed create must not leave the generated
				// name in the spec: the next reconcile would treat it as
				// user-supplied and could adopt a foreign bucket.
				if tt.bucket == "" && config.Spec.Storage.GCS.Bucket != "" {
					t.Errorf("expected spec bucket to remain empty on error, got %q", config.Spec.Storage.GCS.Bucket)
				}
				return
			}

			if config.Spec.Storage.GCS.Bucket != tt.wantBucket {
				t.Errorf("expected bucket %q in spec, got %q", tt.wantBucket, config.Spec.Storage.GCS.Bucket)
			}
			if config.Status.Storage.GCS == nil {
				t.Fatalf("expected status.storage.gcs to be set")
			}
			if config.Status.Storage.GCS.Bucket != tt.wantBucket {
				t.Errorf("expected bucket %q in status, got %q", tt.wantBucket, config.Status.Storage.GCS.Bucket)
			}
			if config.Spec.Storage.ManagementState == "" {
				t.Error("expected ManagementState to be set, got empty")
			}
		})
	}
}

func TestValidateBucketName(t *testing.T) {
	for _, tt := range []struct {
		name    string
		bucket  string
		wantErr string
	}{
		{
			name:   "When the name has no reserved word, it should be accepted",
			bucket: "test-cluster-abc12-image-registry-us-east1",
		},
		{
			name:    "When the name starts with the goog prefix, it should be rejected",
			bucket:  "goognet-abc12-image-registry-us-east1",
			wantErr: `cannot start with the "goog" prefix`,
		},
		{
			name:    "When the name contains google, it should be rejected",
			bucket:  "my-google-abc12-image-registry-us-east1",
			wantErr: `cannot contain "google"`,
		},
		{
			name:    "When the name contains a google lookalike, it should be rejected",
			bucket:  "my-g00gle-abc12-image-registry-us-east1",
			wantErr: `cannot contain "g00gle"`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateBucketName(tt.bucket)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected an error but got nil")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("expected error containing %q, got %q", tt.wantErr, err.Error())
			}
		})
	}
}
