package main

import (
	"strings"
	"testing"
)

func TestGenerateTestSkipVolumeAttributesClass(t *testing.T) {
	gceTests := []struct {
		name           string
		clusterVersion string
		wantSkipVAC    bool
	}{
		{name: "1.30 skips VAC", clusterVersion: "v1.30.5", wantSkipVAC: true},
		{name: "1.31 runs VAC", clusterVersion: "v1.31.0", wantSkipVAC: false},
		{name: "1.36 runs VAC", clusterVersion: "v1.36.4", wantSkipVAC: false},
		{name: "1.37 alpha skips VAC", clusterVersion: "v1.37.0-alpha.1", wantSkipVAC: true},
		{name: "1.37 skips VAC", clusterVersion: "v1.37.3", wantSkipVAC: true},
		{name: "1.38 skips VAC", clusterVersion: "v1.38.0", wantSkipVAC: true},
	}

	for _, tc := range gceTests {
		t.Run("gce/"+tc.name, func(t *testing.T) {
			skip := generateGCETestSkip(&testParameters{clusterVersion: tc.clusterVersion})
			got := strings.Contains(skip, "VolumeAttributesClass")
			if got != tc.wantSkipVAC {
				t.Errorf("generateGCETestSkip(%q) skipVAC = %v, want %v (skip=%q)", tc.clusterVersion, got, tc.wantSkipVAC, skip)
			}
		})
	}

	gkeTests := []struct {
		name           string
		clusterVersion string
		managed        bool
		wantSkipVAC    bool
	}{
		{name: "1.30 skips VAC", clusterVersion: "1.30.5-gke.1000", wantSkipVAC: true},
		{name: "1.32 unmanaged runs VAC", clusterVersion: "1.32.13-gke.3447000", wantSkipVAC: false},
		{name: "1.32 managed skips VAC", clusterVersion: "1.32.13-gke.3447000", managed: true, wantSkipVAC: true},
		{name: "1.36 unmanaged runs VAC", clusterVersion: "1.36.4-gke.1000", wantSkipVAC: false},
		{name: "1.37 unmanaged skips VAC", clusterVersion: "1.37.1-gke.1000", wantSkipVAC: true},
	}

	for _, tc := range gkeTests {
		t.Run("gke/"+tc.name, func(t *testing.T) {
			skip := generateGKETestSkip(&testParameters{
				clusterVersion:      tc.clusterVersion,
				useGKEManagedDriver: tc.managed,
			})
			got := strings.Contains(skip, "VolumeAttributesClass")
			if got != tc.wantSkipVAC {
				t.Errorf("generateGKETestSkip(%q, managed=%v) skipVAC = %v, want %v (skip=%q)", tc.clusterVersion, tc.managed, got, tc.wantSkipVAC, skip)
			}
		})
	}
}
