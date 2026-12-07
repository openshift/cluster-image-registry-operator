package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/component-base/metrics/legacyregistry"
)

var (
	storageReconfigured = prometheus.NewCounter(prometheus.CounterOpts{
		Name: "image_registry_operator_storage_reconfigured_total",
		Help: "Total times the image registry's storage was reconfigured.",
	})
	imagePrunerInstallStatus = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "image_registry_operator_image_pruner_install_status",
		Help: "Installation status code related to the automatic image pruning feature. 0 = not installed, 1 = suspended, 2 = enabled",
	})
	azurePrimaryKeyCache = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "image_registry_operator_azure_key_cache_requests_total",
			Help: "Number of Azure keys cache accesses (hit and miss)",
		},
		[]string{"result"},
	)
	imageStreamTags = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "image_registry_image_stream_tags_total",
			Help: "Number of image stream tags. Source is either 'imported' or 'pushed'. 'location' label shows if the tag lives in one of the 'openshift' namespaces or 'other'",
		},
		[]string{"source", "location"},
	)
	storageType = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "image_registry_storage_type",
			Help: "Holds the storage in use for the image registry",
		},
		[]string{"storage"},
	)
)

func init() {
	// The operator serves /metrics through library-go's authenticated server,
	// which exposes the component-base legacy registry.
	legacyregistry.Registerer().MustRegister(
		storageReconfigured,
		imagePrunerInstallStatus,
		azurePrimaryKeyCache,
		imageStreamTags,
		storageType,
	)
}

// StorageReconfigured keeps track of the number of times the operator got its
// underlying storage reconfigured.
func StorageReconfigured() {
	storageReconfigured.Inc()
}

// ImagePrunerInstallStatus reports the installation state of automatic image pruner CronJob to Prometheus
func ImagePrunerInstallStatus(installed bool, enabled bool) {
	if !installed {
		imagePrunerInstallStatus.Set(0)
		return
	}
	if !enabled {
		imagePrunerInstallStatus.Set(1)
		return
	}
	imagePrunerInstallStatus.Set(2)
}

// ReportOpenShiftImageStreamTags reports the amount of seen ImageStream tags existing in openshift
// namespaces. Receives the total of 'imported' and 'pushed' image streams tags.
func ReportOpenShiftImageStreamTags(imported float64, pushed float64) {
	imageStreamTags.WithLabelValues("imported", "openshift").Set(imported)
	imageStreamTags.WithLabelValues("pushed", "openshift").Set(pushed)
}

// ReportOtherImageStreamTags reports the amount of seen ImageStream tags existing outside the
// openshift namespaces. Receives the total of 'imported' and 'pushed' image streams tags.
func ReportOtherImageStreamTags(imported float64, pushed float64) {
	imageStreamTags.WithLabelValues("imported", "other").Set(imported)
	imageStreamTags.WithLabelValues("pushed", "other").Set(pushed)
}

// ReportStorageType sets the storage in use.
func ReportStorageType(stype string) {
	storageType.WithLabelValues(stype).Set(1)
}

// AzureKeyCacheHit registers a hit on Azure key cache.
func AzureKeyCacheHit() {
	azurePrimaryKeyCache.With(map[string]string{"result": "hit"}).Inc()
}

// AzureKeyCacheMiss registers a miss on Azure key cache.
func AzureKeyCacheMiss() {
	azurePrimaryKeyCache.With(map[string]string{"result": "miss"}).Inc()
}
