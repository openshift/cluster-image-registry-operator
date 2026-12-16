package gcs

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	gstorage "cloud.google.com/go/storage"
	goauth2 "golang.org/x/oauth2/google"
	gapi "google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	goption "google.golang.org/api/option"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"

	configapiv1 "github.com/openshift/api/config/v1"
	imageregistryv1 "github.com/openshift/api/imageregistry/v1"
	operatorapi "github.com/openshift/api/operator/v1"

	regopclient "github.com/openshift/cluster-image-registry-operator/pkg/client"
	"github.com/openshift/cluster-image-registry-operator/pkg/defaults"
	"github.com/openshift/cluster-image-registry-operator/pkg/envvar"
	"github.com/openshift/cluster-image-registry-operator/pkg/storage/util"
)

type GCS struct {
	KeyfileData string
	Region      string
	ProjectID   string
}

type driver struct {
	Context context.Context
	Config  *imageregistryv1.ImageRegistryConfigStorageGCS
	Listers *regopclient.StorageListers

	// httpClient is used only during tests.
	httpClient *http.Client
}

func NewDriver(ctx context.Context, c *imageregistryv1.ImageRegistryConfigStorageGCS, listers *regopclient.StorageListers) *driver {
	return &driver{
		Context: ctx,
		Config:  c,
		Listers: listers,
	}
}

// credentialType extracts the credential type from raw JSON credentials.
func credentialType(authJSON []byte) (goption.CredentialsType, error) {
	var f struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(authJSON, &f); err != nil {
		return "", fmt.Errorf("failed to parse credentials JSON: %w", err)
	}
	return goption.CredentialsType(f.Type), nil
}

// HasNonDefaultUniverseDomain returns true if the GCS credentials
// are configured for a non-default universe domain (e.g. sovereign clouds).
func HasNonDefaultUniverseDomain(listers *regopclient.StorageListers) bool {
	cfg, err := GetConfig(listers)
	if err != nil {
		return false
	}
	authJSON := []byte(cfg.KeyfileData)
	credType, err := credentialType(authJSON)
	if err != nil {
		return false
	}
	creds, err := goauth2.CredentialsFromJSONWithType(context.Background(), authJSON, goauth2.CredentialsType(credType), gstorage.ScopeFullControl)
	if err != nil {
		return false
	}
	ud, err := creds.GetUniverseDomain()
	if err != nil {
		return false
	}
	return ud != "" && ud != "googleapis.com"
}

// getGCSClient returns a client that allows us to interact
// with the GCS services
func (d *driver) getGCSClient() (*gstorage.Client, error) {
	cfg, err := GetConfig(d.Listers)
	if err != nil {
		return nil, err
	}

	if len(d.Config.Region) == 0 {
		d.Config.Region = cfg.Region
		d.Config.ProjectID = cfg.ProjectID
	}

	jsonCreds := []byte(cfg.KeyfileData)
	credType, err := credentialType(jsonCreds)
	if err != nil {
		return nil, err
	}

	creds, err := goauth2.CredentialsFromJSONWithType(d.Context, jsonCreds, goauth2.CredentialsType(credType), gstorage.ScopeFullControl)
	if err != nil {
		return nil, err
	}

	ud, err := creds.GetUniverseDomain()
	if err != nil {
		return nil, fmt.Errorf("failed to get universe domain: %w", err)
	}
	opts := []goption.ClientOption{
		goption.WithAuthCredentialsJSON(credType, jsonCreds),
		goption.WithUniverseDomain(ud),
	}
	if d.httpClient != nil {
		opts = append(opts, goption.WithHTTPClient(d.httpClient))
	}

	gcsClient, err := gstorage.NewClient(d.Context, opts...)
	if err != nil {
		return nil, err
	}

	return gcsClient, nil
}

// GetConfig reads configuration for the GCS cloud platform services.
func GetConfig(listers *regopclient.StorageListers) (*GCS, error) {
	gcsConfig := &GCS{}

	infra, err := util.GetInfrastructure(listers.Infrastructures)
	if err != nil {
		return nil, err
	}

	if infra.Status.PlatformStatus != nil && infra.Status.PlatformStatus.Type == configapiv1.GCPPlatformType {
		gcsConfig.Region = infra.Status.PlatformStatus.GCP.Region
		gcsConfig.ProjectID = infra.Status.PlatformStatus.GCP.ProjectID
	}

	// Look for a user defined secret to get the AWS credentials from first
	sec, err := listers.Secrets.Get(defaults.ImageRegistryPrivateConfigurationUser)
	if err != nil && errors.IsNotFound(err) {
		// Fall back to those provided by the credential minter if nothing is provided by the user
		sec, err = listers.Secrets.Get(defaults.CloudCredentialsName)
		if err != nil {
			return nil, fmt.Errorf("unable to get cluster minted credentials %q: %v", fmt.Sprintf("%s/%s", defaults.ImageRegistryOperatorNamespace, defaults.CloudCredentialsName), err)
		}
		if v, ok := sec.Data["service_account.json"]; ok {
			gcsConfig.KeyfileData = string(v)
		} else {
			return nil, fmt.Errorf("secret %q does not contain required key \"service_account.json\"", fmt.Sprintf("%s/%s", defaults.ImageRegistryOperatorNamespace, defaults.CloudCredentialsName))
		}
	} else if err != nil {
		return nil, err
	} else {
		if v, ok := sec.Data["REGISTRY_STORAGE_GCS_KEYFILE"]; ok {
			gcsConfig.KeyfileData = string(v)
		} else {
			return nil, fmt.Errorf("secret %q does not contain required key \"REGISTRY_STORAGE_GCS_KEYFILE\"", fmt.Sprintf("%s/%s", defaults.ImageRegistryOperatorNamespace, defaults.ImageRegistryPrivateConfigurationUser))
		}
	}

	return gcsConfig, nil
}

func (d *driver) CABundle() (string, bool, error) {
	return "", true, nil
}

func (d *driver) ConfigEnv() (envs envvar.List, err error) {
	envs = append(envs,
		envvar.EnvVar{Name: "REGISTRY_STORAGE", Value: "gcs"},
		envvar.EnvVar{Name: "REGISTRY_STORAGE_GCS_BUCKET", Value: d.Config.Bucket},
		envvar.EnvVar{Name: "REGISTRY_STORAGE_GCS_KEYFILE", Value: "/gcs/keyfile"},
	)
	return
}

func (d *driver) Volumes() ([]corev1.Volume, []corev1.VolumeMount, error) {
	optional := false

	vol := corev1.Volume{
		Name: "registry-storage-keyfile",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: defaults.ImageRegistryPrivateConfiguration,
				Items: []corev1.KeyToPath{
					{
						Key:  "REGISTRY_STORAGE_GCS_KEYFILE",
						Path: "keyfile",
					},
				},
				Optional: &optional,
			},
		},
	}

	mount := corev1.VolumeMount{
		Name:      vol.Name,
		MountPath: "/gcs",
	}

	return []corev1.Volume{vol}, []corev1.VolumeMount{mount}, nil
}

func (d *driver) VolumeSecrets() (map[string]string, error) {
	cfg, err := GetConfig(d.Listers)
	if err != nil {
		return nil, err
	}

	return map[string]string{
		"REGISTRY_STORAGE_GCS_KEYFILE": cfg.KeyfileData,
	}, nil
}

func (d *driver) bucketExists(bucketName string) error {
	client, err := d.getGCSClient()
	if err != nil {
		return err
	}

	_, err = client.Bucket(d.Config.Bucket).Attrs(d.Context)

	return err
}

func (d *driver) StorageExists(cr *imageregistryv1.Config) (bool, error) {
	if len(d.Config.Bucket) == 0 {
		return false, nil
	}

	err := d.bucketExists(d.Config.Bucket)
	if err != nil && stderrors.Is(err, gstorage.ErrBucketNotExist) {
		util.UpdateCondition(cr, defaults.StorageExists, operatorapi.ConditionFalse, "Bucket does not exist", err.Error())
		return false, nil
	} else if err != nil {
		util.UpdateCondition(cr, defaults.StorageExists, operatorapi.ConditionUnknown, "Unknown Error Occurred", err.Error())
		return false, err
	}

	util.UpdateCondition(cr, defaults.StorageExists, operatorapi.ConditionTrue, "GCS Bucket Exists", "")

	return true, nil
}

func (d *driver) StorageChanged(cr *imageregistryv1.Config) bool {
	if !reflect.DeepEqual(cr.Status.Storage.GCS, cr.Spec.Storage.GCS) {
		util.UpdateCondition(cr, defaults.StorageExists, operatorapi.ConditionUnknown, "GCS Configuration Changed", "GCS storage is in an unknown state")
		return true
	}

	// Previous status condition was set to failed because, of tag operation failure,
	// means bucket creation was successful and will retry adding tags.
	if cond := util.FetchCondition(cr, defaults.StorageTagged); cond.Status != operatorapi.ConditionTrue {
		return true
	}

	return false
}

func (d *driver) CreateStorage(cr *imageregistryv1.Config) error {
	gclient, err := d.getGCSClient()
	if err != nil {
		return err
	}

	tagMgr, err := NewTagManager(d.Context, d.Listers, d.Config.Region)
	if err != nil {
		return err
	}
	defer tagMgr.Close()

	// If a bucket name is supplied, and it already exists and we can access it
	// just update the config
	var bucketExists bool
	var bucketCreated bool
	var bucketReused bool
	var reusedAttrs *gstorage.BucketAttrs
	if len(d.Config.Bucket) != 0 {
		if err := d.bucketExists(d.Config.Bucket); err == nil {
			bucketExists = true
		} else if !stderrors.Is(err, gstorage.ErrBucketNotExist) {
			util.UpdateCondition(
				cr,
				defaults.StorageExists,
				operatorapi.ConditionUnknown,
				"Unknown Error Occurred",
				err.Error(),
			)
			return err
		}
	}
	if len(d.Config.Bucket) != 0 && bucketExists {
		if cr.Spec.Storage.ManagementState == "" {
			cr.Spec.Storage.ManagementState = imageregistryv1.StorageManagementStateUnmanaged
		}
		cr.Status.Storage = imageregistryv1.ImageRegistryConfigStorage{
			GCS: d.Config.DeepCopy(),
		}
		util.UpdateCondition(cr, defaults.StorageExists, operatorapi.ConditionTrue, "GCS Bucket Exists", "User supplied GCS bucket exists and is accessible")
	} else {
		// Use a deterministic bucket name to make creation idempotent across
		// controller retries. This prevents orphaned buckets when the Config CR
		// update fails with an optimistic lock conflict (OCPBUGS-138638).
		//
		// The generated name is kept in a local variable until the create
		// succeeded or ownership of the existing bucket is confirmed. d.Config
		// aliases cr.Spec.Storage.GCS, and the controller persists spec
		// changes made during a failed round, so an unvalidated name in
		// d.Config would be treated as user-supplied by the next reconcile
		// and could be adopted without an ownership check.
		bucketName := d.Config.Bucket
		if len(bucketName) == 0 {
			bucketName, err = util.GenerateDeterministicStorageName(d.Listers, d.Config.Region)
			if err != nil {
				return err
			}
			if err := validateBucketName(bucketName); err != nil {
				util.UpdateCondition(cr, defaults.StorageExists, operatorapi.ConditionFalse, "Invalid Bucket Name", err.Error())
				return err
			}
		}
		bucketAttrs := gstorage.BucketAttrs{Location: d.Config.Region}
		bucket := gclient.Bucket(bucketName)

		labels, err := getUserLabels(d.Listers.Infrastructures)
		if err != nil {
			return err
		}
		klog.V(1).Infof("createStorage: %v list of labels will be applied to %s bucket", labels, bucketName)
		bucketAttrs.Labels = labels

		// Set KMS encryption at bucket creation time if configured.
		// This is the correct approach as it:
		// 1. Ensures encryption is applied atomically during bucket creation
		// 2. Avoids the need for storage.buckets.update permission
		// 3. Prevents a window where the bucket exists unencrypted
		if len(d.Config.KeyID) != 0 {
			bucketAttrs.Encryption = &gstorage.BucketEncryption{
				DefaultKMSKeyName: d.Config.KeyID,
			}
			klog.V(1).Infof("createStorage: bucket will be created with KMS encryption using key %s", d.Config.KeyID)
		}

		if err := bucket.Create(d.Context, d.Config.ProjectID, &bucketAttrs); err != nil {
			gerr, ok := err.(*gapi.Error)
			if ok && gerr.Code == http.StatusConflict {
				// GCS bucket names share a global namespace and the API does not
				// report whether an existing bucket is ours, so ownership is
				// verified through the cluster ownership label before reusing.
				owned, attrs, ownErr := d.bucketOwnedByCluster(bucket)
				if ownErr != nil {
					util.UpdateCondition(cr, defaults.StorageExists, operatorapi.ConditionUnknown, "Unable to Check Bucket Ownership", ownErr.Error())
					return ownErr
				}
				if !owned {
					util.UpdateCondition(cr, defaults.StorageExists, operatorapi.ConditionFalse, "Unable to Access Bucket",
						fmt.Sprintf("The bucket %s exists, but it is not owned by this cluster", bucketName))
					return fmt.Errorf("bucket %s exists but is not owned by this cluster", bucketName)
				}
				bucketReused = true
				reusedAttrs = attrs
				klog.Infof("bucket %s already exists and is owned by this cluster, reusing", bucketName)
			} else if ok {
				util.UpdateCondition(cr, defaults.StorageExists, operatorapi.ConditionFalse, strconv.Itoa(gerr.Code), gerr.Error())
				return err
			} else {
				util.UpdateCondition(cr, defaults.StorageExists, operatorapi.ConditionFalse, "Unknown Error Occurred", err.Error())
				return err
			}
		}
		// The bucket was created, or the existing bucket was confirmed to be
		// owned by this cluster; only now is it safe to persist the name.
		d.Config.Bucket = bucketName
		if cr.Spec.Storage.ManagementState == "" {
			cr.Spec.Storage.ManagementState = imageregistryv1.StorageManagementStateManaged
		}
		bucketCreated = true
		cr.Status.Storage = imageregistryv1.ImageRegistryConfigStorage{
			GCS: d.Config.DeepCopy(),
		}
		cr.Spec.Storage.GCS = d.Config.DeepCopy()

		util.UpdateCondition(cr, defaults.StorageExists, operatorapi.ConditionTrue, "Creation Successful", "GCS bucket was successfully created")
		if len(bucketAttrs.Labels) > 0 {
			util.UpdateCondition(cr, defaults.StorageLabeled, operatorapi.ConditionTrue, "Bucket Labeled Successfully",
				fmt.Sprintf("Successfully added user-defined labels to %s storage bucket", d.Config.Bucket))
		}
	}

	// TODO: Wait until the bucket exists

	// KMS encryption is set at bucket creation time (see bucketAttrs.Encryption above).
	// For operator-created buckets, encryption is applied atomically during bucket.Create().
	// For user-provided existing buckets (Unmanaged), the operator does not modify encryption
	// settings to avoid unintended changes to user-managed resources. Users must configure
	// encryption on existing buckets themselves before providing them to the operator.
	//
	// Note: Encryption is best-effort. If KMS key configuration fails during bucket creation,
	// the bucket is still created with Google-managed encryption keys (GCS default).
	if bucketCreated {
		// Report encryption status based on whether KeyID was configured
		if len(d.Config.KeyID) != 0 {
			if bucketReused {
				// The create returned 409, so the configured key was not
				// applied by this reconcile; the bucket keeps the key it was
				// created with. Report encryption as successful only when the
				// reused bucket's default KMS key matches the configured one,
				// since the operator does not re-encrypt existing buckets.
				if reusedAttrs != nil && reusedAttrs.Encryption != nil && reusedAttrs.Encryption.DefaultKMSKeyName == d.Config.KeyID {
					util.UpdateCondition(cr, defaults.StorageEncrypted, operatorapi.ConditionTrue, "Encryption Successful", "The reused GCS bucket is encrypted with the configured KMS key")
				} else {
					util.UpdateCondition(cr, defaults.StorageEncrypted, operatorapi.ConditionFalse, "Encryption Key Mismatch",
						fmt.Sprintf("The GCS bucket %s is not encrypted with the configured KMS key %s; the operator does not change the encryption of existing buckets", d.Config.Bucket, d.Config.KeyID))
				}
			} else {
				util.UpdateCondition(cr, defaults.StorageEncrypted, operatorapi.ConditionTrue, "Encryption Successful", "KMS encryption was successfully enabled on the GCS bucket")
			}
		}
		// add user-defined tags to the created storage bucket and update `StorageTagged` condition.
		err = tagMgr.AddTagsToStorageBucket(d.Context, cr)
		return updateTagCondition(cr, err)
	} else {
		if !reflect.DeepEqual(cr.Status.Storage.GCS, d.Config) {
			cr.Status.Storage = imageregistryv1.ImageRegistryConfigStorage{
				GCS: d.Config.DeepCopy(),
			}
		}
	}

	// Previous status condition was set to failed because, of tag operation failure,
	// means bucket creation was successful and hence will only try adding tags.
	if cond := util.FetchCondition(cr, defaults.StorageTagged); cond.Reason == gcpTagsFailedStatusReason && cond.Status == operatorapi.ConditionTrue {
		err = tagMgr.AddTagsToStorageBucket(d.Context, cr)
		return updateTagCondition(cr, err)
	}

	return nil
}

// validateBucketName rejects the generated names that GCS reserves for Google.
// GenerateDeterministicStorageName already covers the rules that are common to
// the storage backends; the "goog" prefix and the "google" lookalikes are GCS
// specific, which is why they are checked here and not in the shared helper.
// Google also matches against an undisclosed list of misspellings for abuse
// prevention, so this only rejects the obvious ones.
// https://docs.cloud.google.com/storage/docs/buckets#naming
func validateBucketName(name string) error {
	if strings.HasPrefix(name, "goog") {
		return fmt.Errorf("bucket name %s is invalid: GCS bucket names cannot start with the \"goog\" prefix", name)
	}
	for _, lookalike := range []string{"google", "g00gle"} {
		if strings.Contains(name, lookalike) {
			return fmt.Errorf("bucket name %s is invalid: GCS bucket names cannot contain %q", name, lookalike)
		}
	}
	return nil
}

// bucketOwnedByCluster reports whether the bucket carries this cluster's
// ownership label, i.e. whether it was created by a previous reconcile of
// this operator. It also returns the bucket attributes so that callers can
// report accurate conditions (e.g. encryption) for reused buckets.
func (d *driver) bucketOwnedByCluster(bucket *gstorage.BucketHandle) (bool, *gstorage.BucketAttrs, error) {
	attrs, err := bucket.Attrs(d.Context)
	if err != nil {
		// Buckets created by this operator are readable with its credentials.
		// A bucket that cannot be read, or no longer exists, is not one this
		// cluster owns; a later reconcile retries the create and self-heals.
		// The storage client wraps 404 responses in ErrBucketNotExist, so a
		// plain API error code check would never match them.
		if gerr, ok := err.(*gapi.Error); ok && gerr.Code == http.StatusForbidden {
			return false, nil, nil
		}
		if stderrors.Is(err, gstorage.ErrBucketNotExist) {
			return false, nil, nil
		}
		return false, nil, err
	}
	infra, err := util.GetInfrastructure(d.Listers.Infrastructures)
	if err != nil {
		return false, nil, err
	}
	return attrs.Labels[fmt.Sprintf(ocpDefaultLabelFmt, infra.Status.InfrastructureName)] == "owned", attrs, nil
}

func (d *driver) RemoveStorage(cr *imageregistryv1.Config) (bool, error) {
	if cr.Spec.Storage.ManagementState != imageregistryv1.StorageManagementStateManaged {
		return false, nil
	}
	gclient, err := d.getGCSClient()
	if err != nil {
		return false, err
	}

	itr := gclient.Bucket(d.Config.Bucket).Objects(d.Context, nil)
	klog.V(5).Infof("deleting all objects in bucket %s", d.Config.Bucket)
	for attr, err := itr.Next(); err == nil || err != iterator.Done; {
		if err != nil {
			return false, err
		}
		klog.V(5).Infof("deleting object %s", attr.Name)
		deleteErr := gclient.Bucket(attr.Bucket).Object(attr.Name).Delete(d.Context)
		if deleteErr != nil {
			return false, deleteErr
		}
	}

	if err = gclient.Bucket(d.Config.Bucket).Delete(d.Context); err != nil {
		util.UpdateCondition(cr, defaults.StorageExists, operatorapi.ConditionTrue, "", err.Error())
		return false, err
	}

	if len(cr.Spec.Storage.GCS.Bucket) != 0 {
		cr.Spec.Storage.GCS.Bucket = ""
	}

	d.Config.Bucket = ""

	if !reflect.DeepEqual(cr.Status.Storage.GCS, d.Config) {
		cr.Status.Storage = imageregistryv1.ImageRegistryConfigStorage{
			GCS: d.Config.DeepCopy(),
		}
	}

	util.UpdateCondition(cr, defaults.StorageExists, operatorapi.ConditionFalse, "GCS Bucket Deleted", "The GCS bucket has been removed.")

	return true, nil
}

// ID return the underlying storage identificator, on this case the bucket name.
func (d *driver) ID() string {
	return d.Config.Bucket
}
