package util

import (
	"fmt"
	"math/rand"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metaapi "k8s.io/apimachinery/pkg/apis/meta/v1"

	configv1 "github.com/openshift/api/config/v1"
	imageregistryv1 "github.com/openshift/api/imageregistry/v1"
	operatorapi "github.com/openshift/api/operator/v1"
	configlisters "github.com/openshift/client-go/config/listers/config/v1"

	regopclient "github.com/openshift/cluster-image-registry-operator/pkg/client"
	"github.com/openshift/cluster-image-registry-operator/pkg/defaults"
)

// TestFeatureGateName is a constant use in helper function for testing
const TestFeatureGateName = "TestFeatureGate"

// multiDashes is a regexp matching multiple dashes in a sequence.
var multiDashes = regexp.MustCompile(`-{2,}`)

// UpdateCondition will update or add the provided condition.
func UpdateCondition(cr *imageregistryv1.Config, conditionType string, status operatorapi.ConditionStatus, reason string, message string) {
	found := false
	condition := &operatorapi.OperatorCondition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metaapi.Now(),
	}
	conditions := []operatorapi.OperatorCondition{}

	for _, c := range cr.Status.Conditions {
		if condition.Type != c.Type {
			conditions = append(conditions, c)
			continue
		}
		if c.Status != condition.Status {
			c.Status = condition.Status
			c.LastTransitionTime = condition.LastTransitionTime
		}
		if c.Reason != condition.Reason {
			c.Reason = condition.Reason
		}
		if c.Message != condition.Message {
			c.Message = condition.Message
		}
		conditions = append(conditions, c)
		found = true
	}

	if !found {
		conditions = append(conditions, *condition)
	}

	cr.Status.Conditions = conditions
}

// FetchCondition will return the provided condition.
func FetchCondition(cr *imageregistryv1.Config, conditionType string) (c operatorapi.OperatorCondition) {
	for _, c = range cr.Status.Conditions {
		if conditionType == c.Type {
			return c
		}
	}
	return
}

// GetInfrastructure gets information about the cloud platform that the cluster is
// installed on including the Type, Region, and other platform specific information.
func GetInfrastructure(lister configlisters.InfrastructureLister) (*configv1.Infrastructure, error) {
	return lister.Get("cluster")
}

// GetValueFromSecret gets value for key in a secret
// or returns an error if it does not exist
func GetValueFromSecret(sec *corev1.Secret, key string) (string, error) {
	if v, ok := sec.Data[key]; ok {
		return string(v), nil
	}
	return "", fmt.Errorf("secret %q does not contain required key %q", fmt.Sprintf("%s/%s", sec.Namespace, sec.Name), key)
}

// GenerateStorageName generates a unique name for the storage
// medium that the registry will use
func GenerateStorageName(listers *regopclient.StorageListers, additionalInfo ...string) (string, error) {
	// Get the infrastructure name
	infra, err := GetInfrastructure(listers.Infrastructures)
	if err != nil {
		return "", err
	}

	// A slice to store the parts of our name
	var parts []string

	// Put the infrastructure name first
	parts = append(parts, infra.Status.InfrastructureName)

	// Image Registry Name second
	parts = append(parts, defaults.ImageRegistryName)

	// Additional information provided to the function third
	for _, i := range additionalInfo {
		if len(i) != 0 {
			parts = append(parts, i)
		}
	}

	// Join the slice together with dashes, removing any occurrence of
	// multiple dashes in a row as some cloud providers consider this
	// invalid.
	name := multiDashes.ReplaceAllString(strings.Join(parts, "-"), "-")

	// Check the length and pad or truncate as needed
	switch {
	case len(name) == 61:
		// if the name is 61 chars, we don't have room for a dash before the padding
		name = name + string(byte(97+rand.Intn(25)))
	case len(name) < 62:
		padding := 62 - len(name) - 1
		bytes := make([]byte, padding)
		for i := 0; i < padding; i++ {
			bytes[i] = byte(97 + rand.Intn(25)) // a=97 and z=97+25
		}
		name = fmt.Sprintf("%s-%s", name, string(bytes))
	case len(name) >= 62:
		name = name[0:62]
		if before, hasDash := strings.CutSuffix(name, "-"); hasDash {
			name = before + string(byte(97+rand.Intn(25)))
		}
	}

	return strings.ToLower(name), nil
}

// GenerateDeterministicStorageName generates a deterministic, non-random name
// for the storage medium. This is used as the first bucket name attempt,
// making bucket creation idempotent across controller retries. If this name
// collides with a bucket owned by another account or project, the caller
// should return an error (do not fall back to random names).
//
// The name is built as <infrastructureName>-image-registry[-<additionalInfo>...]
// and respects the naming rules that S3 and GCS have in common:
//
//   - between 3 and 63 characters: the infrastructure name is never empty, and
//     the result is truncated at 62 characters;
//   - lowercase letters, numbers and dashes only, with consecutive dashes
//     collapsed into one;
//   - starts and ends with a letter or a number, so a dash left at the end by
//     the truncation is replaced;
//   - cannot be read as an IP address, because of the "-image-registry-" infix;
//   - globally unique, because the infrastructure name carries the installer's
//     random suffix and comes first, so truncation never removes it.
//
// Rules that are specific to one backend are left to its driver. GCS, for
// instance, additionally rejects names that start with "goog" or that contain
// a lookalike of "google"; see validateBucketName in pkg/storage/gcs.
//
// References:
// https://docs.aws.amazon.com/AmazonS3/latest/userguide/bucketnamingrules.html
// https://docs.cloud.google.com/storage/docs/buckets#naming
func GenerateDeterministicStorageName(listers *regopclient.StorageListers, additionalInfo ...string) (string, error) {
	infra, err := GetInfrastructure(listers.Infrastructures)
	if err != nil {
		return "", err
	}

	var parts []string
	parts = append(parts, infra.Status.InfrastructureName)
	parts = append(parts, defaults.ImageRegistryName)

	for _, i := range additionalInfo {
		if len(i) != 0 {
			parts = append(parts, i)
		}
	}

	name := multiDashes.ReplaceAllString(strings.Join(parts, "-"), "-")

	if len(name) > 62 {
		name = name[0:62]
	}
	if before, hasDash := strings.CutSuffix(name, "-"); hasDash {
		name = before + "s"
	}

	return strings.ToLower(name), nil
}
