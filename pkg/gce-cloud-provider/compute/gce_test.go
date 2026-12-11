/*
Copyright 2023 The Kubernetes Authors.


Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package gcecloudprovider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"cloud.google.com/go/compute/metadata"
	"golang.org/x/oauth2"

	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/constants"
)

type mockTokenSource struct{}

func (*mockTokenSource) Token() (*oauth2.Token, error) {
	return &oauth2.Token{
		AccessToken:  "access",
		TokenType:    "Bearer",
		RefreshToken: "refresh",
		Expiry:       time.Now().Add(1 * time.Hour),
	}, nil
}
func TestIsGCEError(t *testing.T) {
	testCases := []struct {
		name          string
		inputErr      error
		reason        string
		expIsGCEError bool
	}{
		{
			name:          "Not googleapi.Error",
			inputErr:      errors.New("I am not a googleapi.Error"),
			reason:        "notFound",
			expIsGCEError: false,
		},
		{
			name: "googleapi.Error not found error",
			inputErr: &googleapi.Error{
				Code: http.StatusNotFound,
				Errors: []googleapi.ErrorItem{
					{
						Reason: "notFound",
					},
				},
				Message: "Not found",
			},
			reason:        "notFound",
			expIsGCEError: true,
		},
		{
			name: "wrapped googleapi.Error",
			inputErr: fmt.Errorf("encountered not found: %w", &googleapi.Error{
				Code: http.StatusNotFound,
				Errors: []googleapi.ErrorItem{
					{
						Reason: "notFound",
					},
				},
				Message: "Not found",
			},
			),
			reason:        "notFound",
			expIsGCEError: true,
		},
		{
			name:          "nil error",
			inputErr:      nil,
			reason:        "notFound",
			expIsGCEError: false,
		},
	}

	for _, tc := range testCases {
		t.Logf("Running test: %v", tc.name)
		isGCEError := IsGCEError(tc.inputErr, tc.reason)
		if tc.expIsGCEError != isGCEError {
			t.Fatalf("Got isGCEError '%t', expected '%t'", isGCEError, tc.expIsGCEError)
		}
	}
}

func TestErrorIsGCPViolationRegex(t *testing.T) {
	testCases := []struct {
		name           string
		inputErr       error
		expectedResult bool
	}{
		{
			name:           "is gcp org violation error, error code 400",
			inputErr:       errors.New("Failed to scale up: googleapi: Error 400: 'us-central1' violates constraint '`constraints/gcp.resourceLocations`' on the resource 'projects/test-project/locations/us-central1/clusters/test-cluster/nodePools/test-node-pool'"),
			expectedResult: true,
		},
		{
			name:           "is gcp org violation error, error code 412",
			inputErr:       errors.New("createSnapshot for content [snapcontent-xyz]: error occurred in createSnapshotWrapper: failed to take snapshot of the volume projects/test-project/regions/europe-west3/disks/pvc-test: \"rpc error: code = Internal desc = Failed to create snapshot: googleapi: Error 412: Location EU violates constraint constraints/gcp.resourceLocations on the resource projects/test-project/global/snapshots/snapshot-xyz., conditionNotMet\""),
			expectedResult: true,
		},
		{
			name:           "is not gcp org violation, error doesn't match",
			inputErr:       errors.New("createSnapshot for content [snapcontent-xyz]: error occurred in createSnapshotWrapper: failed to take snapshot of the volume projects/test-project/regions/europe-west3/disks/pvc-test: \"rpc error: code = Internal desc = Failed to create snapshot: googleapi: Error 500: Location EU violates constraint constraints/gcp.resourceLocations on the resource projects/test-project/global/snapshots/snapshot-xyz., conditionNotMet\""),
			expectedResult: false,
		},
		{
			name:           "is not gcp org violation error",
			inputErr:       errors.New("Some incorrect error message"),
			expectedResult: false,
		},
	}

	for _, tc := range testCases {
		t.Logf("Running test: %v", tc.name)
		result := IsGCPOrgViolationError(tc.inputErr)
		if tc.expectedResult != result {
			t.Fatalf("Got '%t', expected '%t'", result, tc.expectedResult)
		}
	}
}

func TestErrorIsSnapshotExistsError(t *testing.T) {
	testCases := []struct {
		name           string
		inputErr       error
		expectedResult bool
	}{
		{
			name:           "is snapshot already exists error",
			inputErr:       errors.New("The resource projects/test-project/global/snapshots/snapshot-xyz already exists, alreadyExists"),
			expectedResult: true,
		},
		{
			name:           "is not snapshot already exists error",
			inputErr:       errors.New("Some incorrect error message"),
			expectedResult: false,
		},
	}

	for _, tc := range testCases {
		t.Logf("Running test: %v", tc.name)
		result := IsSnapshotAlreadyExistsError(tc.inputErr)
		if tc.expectedResult != result {
			t.Fatalf("Got '%t', expected '%t'", result, tc.expectedResult)
		}
	}
}

func TestGetComputeVersion(t *testing.T) {
	testCases := []struct {
		name               string
		computeEndpoint    *url.URL
		computeEnvironment Environment
		computeVersion     GCEAPIVersion
		expectedEndpoint   string
		expectError        bool
	}{

		{
			name:               "check for production environment",
			computeEndpoint:    convertStringToURL("https://compute.googleapis.com"),
			computeEnvironment: EnvironmentProduction,
			computeVersion:     GCEAPIVersionBeta,
			expectedEndpoint:   "https://compute.googleapis.com/compute/beta/",
			expectError:        false,
		},
		{
			name:               "check for staging environment",
			computeEndpoint:    convertStringToURL("https://compute.googleapis.com"),
			computeEnvironment: EnvironmentStaging,
			computeVersion:     GCEAPIVersionV1,
			expectedEndpoint:   "https://compute.googleapis.com/compute/staging_v1/",
			expectError:        false,
		},
		{
			name:               "check for random string as endpoint",
			computeEndpoint:    convertStringToURL(""),
			computeEnvironment: "prod",
			computeVersion:     "v1",
			expectedEndpoint:   "compute/v1/",
			expectError:        true,
		},
	}
	for _, tc := range testCases {
		ctx := context.Background()
		computeOpts, err := getComputeVersion(ctx, nil, &mockTokenSource{}, tc.computeEndpoint, tc.computeEnvironment, tc.computeVersion, 0, "")
		service, _ := compute.NewService(ctx, computeOpts...)
		gotEndpoint := service.BasePath
		if err != nil && !tc.expectError {
			t.Fatalf("Got error %v", err)
		}
		if gotEndpoint != tc.expectedEndpoint && !tc.expectError {
			t.Fatalf("expected endpoint %s, got endpoint %s", tc.expectedEndpoint, gotEndpoint)
		}
	}

}

func convertStringToURL(urlString string) *url.URL {
	parsedURL, err := url.ParseRequestURI(urlString)
	if err != nil {
		return nil
	}
	return parsedURL
}

type errorTokenSource struct{}

func (*errorTokenSource) Token() (*oauth2.Token, error) {
	return nil, errors.New("auth failed transient error")
}

func TestCreateCloudService(t *testing.T) {
	testCases := []struct {
		name                 string
		tokenSource          oauth2.TokenSource
		failCloseOnAuthError bool
		expectError          bool
	}{
		{
			name:                 "failClose=false, auth fails -> Success (legacy behavior, proceed with nil options)",
			tokenSource:          &errorTokenSource{},
			failCloseOnAuthError: false,
			expectError:          false,
		},
		{
			name:                 "failClose=true, auth fails -> Error (fail-close behavior)",
			tokenSource:          &errorTokenSource{},
			failCloseOnAuthError: true,
			expectError:          true,
		},
		{
			name:                 "failClose=true, auth succeeds -> Success",
			tokenSource:          &mockTokenSource{},
			failCloseOnAuthError: true,
			expectError:          false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			// We use dummy values for other parameters as they are not critical for auth failure testing
			_, err := createCloudService(ctx, "test-version", nil, tc.tokenSource, nil, EnvironmentProduction, tc.failCloseOnAuthError, 1*time.Nanosecond, "")
			if tc.expectError && err == nil {
				t.Fatalf("Expected error, but got nil")
			}
			if !tc.expectError && err != nil {
				t.Fatalf("Expected no error, but got: %v", err)
			}
		})
	}
}

func TestNewOauthClient_TransportConfig(t *testing.T) {
	ctx := context.Background()
	client, err := newOauthClient(ctx, &mockTokenSource{}, 5*time.Second)
	if err != nil {
		t.Fatalf("unexpected error creating oauth client: %v", err)
	}
	if client == nil {
		t.Fatalf("expected non-nil client")
	}

	oauth2Transport, ok := client.Transport.(*oauth2.Transport)
	if !ok {
		t.Fatalf("expected client.Transport to be *oauth2.Transport, got %T", client.Transport)
	}

	baseTransport, ok := oauth2Transport.Base.(*http.Transport)
	if !ok {
		t.Fatalf("expected oauth2Transport.Base to be *http.Transport, got %T", oauth2Transport.Base)
	}

	if baseTransport.ResponseHeaderTimeout != 60*time.Second {
		t.Errorf("expected ResponseHeaderTimeout to be 60s, got %v", baseTransport.ResponseHeaderTimeout)
	}
	if !baseTransport.ForceAttemptHTTP2 {
		t.Errorf("expected ForceAttemptHTTP2 to be true, got %v", baseTransport.ForceAttemptHTTP2)
	}
	if baseTransport.MaxIdleConns != 100 {
		t.Errorf("expected MaxIdleConns to be 100, got %v", baseTransport.MaxIdleConns)
	}
	if baseTransport.IdleConnTimeout != 90*time.Second {
		t.Errorf("expected IdleConnTimeout to be 90s, got %v", baseTransport.IdleConnTimeout)
	}
	if baseTransport.TLSHandshakeTimeout != 10*time.Second {
		t.Errorf("expected TLSHandshakeTimeout to be 10s, got %v", baseTransport.TLSHandshakeTimeout)
	}
	if baseTransport.ExpectContinueTimeout != 1*time.Second {
		t.Errorf("expected ExpectContinueTimeout to be 1s, got %v", baseTransport.ExpectContinueTimeout)
	}
	if baseTransport.DialContext == nil {
		t.Errorf("expected DialContext to be non-nil")
	}
}

type failingTokenSource struct{ calls int }

func (f *failingTokenSource) Token() (*oauth2.Token, error) {
	f.calls++
	return nil, errors.New("boom")
}

func TestNewLazyOAuthHTTPClientSharesTransportAndIsLazy(t *testing.T) {
	if _, err := NewLazyOAuthHTTPClient(nil); err == nil {
		t.Fatal("expected error for nil tokenSource")
	}
	ts := &failingTokenSource{}
	c1, err := NewLazyOAuthHTTPClient(ts)
	if err != nil {
		t.Fatalf("NewLazyOAuthHTTPClient: %v", err)
	}
	c2, err := NewLazyOAuthHTTPClient(&mockTokenSource{})
	if err != nil {
		t.Fatalf("NewLazyOAuthHTTPClient(2): %v", err)
	}
	if ts.calls != 0 {
		t.Fatalf("expected lazy client not to fetch token, got %d calls", ts.calls)
	}
	t1 := c1.Transport.(*oauth2.Transport).Base.(*http.Transport)
	t2 := c2.Transport.(*oauth2.Transport).Base.(*http.Transport)
	if t1 != t2 || t1.MaxIdleConnsPerHost != 100 {
		t.Fatalf("expected shared base transport with MaxIdleConnsPerHost=100, got %p vs %p (%d)", t1, t2, t1.MaxIdleConnsPerHost)
	}
}

func TestNewCloudProviderFromHTTPClientAndEndpointCopy(t *testing.T) {
	baseURL, _ := url.Parse("https://compute.example.com")
	hc := &http.Client{}
	cp, err := NewCloudProviderFromHTTPClient(context.Background(), hc, CloudProviderOptions{
		VendorVersion:   "v1.0.0",
		Project:         "tenant-proj",
		Zone:            "us-central1-a",
		ComputeEndpoint: baseURL,
	})
	if err != nil {
		t.Fatalf("NewCloudProviderFromHTTPClient: %v", err)
	}
	if baseURL.Path != "" {
		t.Fatalf("ComputeEndpoint mutated to %q", baseURL.Path)
	}
	if cp.httpClient != hc || cp.project != "tenant-proj" || cp.zone != "us-central1-a" {
		t.Fatalf("unexpected CloudProvider fields: %+v", cp)
	}
	if _, err := NewCloudProviderFromHTTPClient(context.Background(), nil, CloudProviderOptions{Project: "p", Zone: "z"}); err == nil {
		t.Fatal("expected error for nil httpClient")
	}
	if _, err := NewCloudProviderFromHTTPClient(context.Background(), hc, CloudProviderOptions{}); err == nil {
		t.Fatal("expected error for empty project/zone")
	}
}

func TestReadProjectAndZone(t *testing.T) {
	origOnGCE, origGet := metadataOnGCE, metadataGet
	t.Cleanup(func() { metadataOnGCE, metadataGet = origOnGCE, origGet })

	cfgPath := filepath.Join(t.TempDir(), "gce.conf")
	if err := os.WriteFile(cfgPath, []byte("[global]\nproject-id = host-proj\nzone = us-central1-a\ntoken-url = https://alt.example/token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	metadataOnGCE = func(context.Context) bool { return false }
	proj, zone, ud, err := ReadProjectAndZone(context.Background(), cfgPath)
	if err != nil || proj != "host-proj" || zone != "us-central1-a" || ud != "" {
		t.Fatalf("ReadProjectAndZone = (%q, %q, %q, %v)", proj, zone, ud, err)
	}

	metadataOnGCE = func(context.Context) bool { return true }
	metadataGet = func(context.Context, string) (string, error) { return "", metadata.NotDefinedError("universe") }
	if _, _, ud, err := ReadProjectAndZone(context.Background(), cfgPath); err != nil || ud != "" {
		t.Fatalf("NotDefinedError = (%q, %v); want empty, nil", ud, err)
	}

	metadataGet = func(context.Context, string) (string, error) { return "", errors.New("md down") }
	if _, _, _, err := ReadProjectAndZone(context.Background(), cfgPath); err == nil {
		t.Fatal("expected metadata error when universe domain lookup fails")
	}
}

func TestComputeUserAgent(t *testing.T) {
	defaultUA := fmt.Sprintf("GCE CSI Driver/v1.15.0 (%s %s)", runtime.GOOS, runtime.GOARCH)
	testCases := []struct {
		name         string
		pdcsiVersion string
		want         string
	}{
		{
			name:         "unset",
			pdcsiVersion: "",
			want:         defaultUA,
		},
		{
			name:         "whitespace only",
			pdcsiVersion: "   ",
			want:         defaultUA,
		},
		{
			name:         "GKE_PDCSI_VERSION set",
			pdcsiVersion: "1.37.23",
			want:         defaultUA + " gke-pd-csi/1.37.23",
		},
		{
			name:         "GKE_PDCSI_VERSION trimmed",
			pdcsiVersion: " 1.37.23 ",
			want:         defaultUA + " gke-pd-csi/1.37.23",
		},
		{
			name:         "GKE_PDCSI_VERSION with build metadata",
			pdcsiVersion: "1.37.23+gke.1",
			want:         defaultUA + " gke-pd-csi/1.37.23+gke.1",
		},
		{
			name:         "invalid newline rejected",
			pdcsiVersion: "1.37.23\r\nbad",
			want:         defaultUA,
		},
		{
			name:         "invalid space and paren rejected",
			pdcsiVersion: "1.37.23) bad",
			want:         defaultUA,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(constants.EnvGKEPDCSIVersion, tc.pdcsiVersion)
			if got := computeUserAgent("v1.15.0"); got != tc.want {
				t.Errorf("computeUserAgent() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCreateCloudServices_UserAgent(t *testing.T) {
	t.Setenv(constants.EnvGKEPDCSIVersion, "1.37.23")
	want := fmt.Sprintf("GCE CSI Driver/test-version (%s %s) gke-pd-csi/1.37.23", runtime.GOOS, runtime.GOARCH)
	ctx := context.Background()

	v1Svc, err := createCloudService(ctx, "test-version", nil, &mockTokenSource{}, nil, EnvironmentProduction, true, 5*time.Second, "")
	if err != nil {
		t.Fatalf("createCloudService() unexpected error: %v", err)
	}
	if v1Svc.UserAgent != want {
		t.Errorf("createCloudService().UserAgent = %q, want %q", v1Svc.UserAgent, want)
	}

	betaSvc, err := createBetaCloudService(ctx, "test-version", nil, &mockTokenSource{}, nil, EnvironmentProduction, true, 5*time.Second, "")
	if err != nil {
		t.Fatalf("createBetaCloudService() unexpected error: %v", err)
	}
	if betaSvc.UserAgent != want {
		t.Errorf("createBetaCloudService().UserAgent = %q, want %q", betaSvc.UserAgent, want)
	}

	alphaSvc, err := createAlphaCloudService(ctx, "test-version", nil, &mockTokenSource{}, nil, EnvironmentProduction, true, 5*time.Second, "")
	if err != nil {
		t.Fatalf("createAlphaCloudService() unexpected error: %v", err)
	}
	if alphaSvc.UserAgent != want {
		t.Errorf("createAlphaCloudService().UserAgent = %q, want %q", alphaSvc.UserAgent, want)
	}

	cp, err := NewCloudProviderFromHTTPClient(ctx, &http.Client{}, CloudProviderOptions{
		Project:       "p",
		Zone:          "z",
		VendorVersion: "test-version",
	})
	if err != nil {
		t.Fatalf("NewCloudProviderFromHTTPClient() unexpected error: %v", err)
	}
	if cp.service.UserAgent != want {
		t.Errorf("NewCloudProviderFromHTTPClient().service.UserAgent = %q, want %q", cp.service.UserAgent, want)
	}
	if cp.betaService.UserAgent != want {
		t.Errorf("NewCloudProviderFromHTTPClient().betaService.UserAgent = %q, want %q", cp.betaService.UserAgent, want)
	}
	if cp.alphaService.UserAgent != want {
		t.Errorf("NewCloudProviderFromHTTPClient().alphaService.UserAgent = %q, want %q", cp.alphaService.UserAgent, want)
	}
}
