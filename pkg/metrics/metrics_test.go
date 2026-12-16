package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestStorageReconfigured(t *testing.T) {
	before := testutil.ToFloat64(storageReconfigured)

	for range 5 {
		StorageReconfigured()
	}

	if got := testutil.ToFloat64(storageReconfigured) - before; got != 5 {
		t.Errorf("counter increased by %.0f, want 5", got)
	}
}

func TestImagePrunerInstallStatus(t *testing.T) {
	for _, tc := range []struct {
		name      string
		installed bool
		enabled   bool
		want      float64
	}{
		{name: "not installed", installed: false, enabled: false, want: 0},
		{name: "not installed but enabled", installed: false, enabled: true, want: 0},
		{name: "installed and suspended", installed: true, enabled: false, want: 1},
		{name: "installed and enabled", installed: true, enabled: true, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ImagePrunerInstallStatus(tc.installed, tc.enabled)

			if got := testutil.ToFloat64(imagePrunerInstallStatus); got != tc.want {
				t.Errorf("gauge = %.0f, want %.0f", got, tc.want)
			}
		})
	}
}
