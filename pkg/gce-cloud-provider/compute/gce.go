/*
Copyright 2018 The Kubernetes Authors.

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
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2/google"
	"golang.org/x/time/rate"
	"google.golang.org/api/option"
	"gopkg.in/gcfg.v1"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/common"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/constants"
	"sigs.k8s.io/gcp-compute-persistent-disk-csi-driver/pkg/gce-cloud-provider/compute/tenancy"

	"cloud.google.com/go/compute/metadata"
	rscmgr "cloud.google.com/go/resourcemanager/apiv3"
	"golang.org/x/oauth2"
	computealpha "google.golang.org/api/compute/v0.alpha"
	computebeta "google.golang.org/api/compute/v0.beta"
	"google.golang.org/api/compute/v1"
	computev1 "google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"k8s.io/utils/strings/slices"
)

type Environment string

const (
	TokenURL                        = "https://accounts.google.com/o/oauth2/token"
	diskSourceURITemplateSingleZone = "projects/%s/zones/%s/disks/%s"       // {gce.projectID}/zones/{disk.Zone}/disks/{disk.Name}"
	diskSourceURITemplateRegional   = "projects/%s/regions/%s/disks/%s"     //{gce.projectID}/regions/{disk.Region}/disks/repd"
	diskTypeURITemplateSingleZone   = "projects/%s/zones/%s/diskTypes/%s"   // {gce.projectID}/zones/{disk.Zone}/diskTypes/{disk.Type}"
	diskTypeURITemplateRegional     = "projects/%s/regions/%s/diskTypes/%s" // {gce.projectID}/regions/{disk.Region}/diskTypes/{disk.Type}"

	regionURITemplate = "projects/%s/regions/%s"

	replicaZoneURITemplateSingleZone             = "projects/%s/zones/%s" // {gce.projectID}/zones/{disk.Zone}
	EnvironmentStaging               Environment = "staging"
	EnvironmentProduction            Environment = "production"

	defaultUniverseDomain = "googleapis.com"

	// gcpTagsRequestRateLimit is the tag request rate limit per second.
	gcpTagsRequestRateLimit = 8

	// gceConvertRequestRateLimit is the disk conversion request rate limit per
	// second. GCE allows 375 disk conversion calls per minute per region, so
	// this stays under that with room for the calls a retry makes.
	gceConvertRequestRateLimit = 5

	// gceConvertRequestTokenBucketSize is the burst size for disk conversion
	// requests, so that a batch of volumes being converted together is not
	// spread out any more than the limit requires.
	gceConvertRequestTokenBucketSize = 5

	// gcpTagsRequestTokenBucketSize is the burst/token bucket size used
	// for limiting API requests.
	gcpTagsRequestTokenBucketSize = 8

	pollTimeout = 30 * time.Second
)

func universeDomainOrDefault(ud string) string {
	if ud == "" {
		return defaultUniverseDomain
	}
	return ud
}

func resourceManagerHost(universeDomain string) string {
	return "cloudresourcemanager." + universeDomainOrDefault(universeDomain)
}

func computeParentPath(universeDomain, project, scopeType, scope string, resourceType ResourceType, resourceID uint64) string {
	ud := universeDomainOrDefault(universeDomain)
	if scopeType != "" {
		return fmt.Sprintf("//compute.%s/projects/%s/%s/%s/%s/%d", ud, project, scopeType, scope, resourceType, resourceID)
	}
	return fmt.Sprintf("//compute.%s/projects/%s/global/%s/%d", ud, project, resourceType, resourceID)
}

var (
	ssAlreadyExistsRegex          = regexp.MustCompile("The resource [^']+ already exists")
	gcpErrorCodeRegex             = regexp.MustCompile(`Error (\d+)`)
	orgPolicyConstraintErrorCodes = []string{"400", "412"}
)

// ResourceType indicates the type of a compute resource.
type ResourceType string

var (
	// snapshotsType is the resource type of compute snapshots.
	snapshotsType ResourceType = "snapshots"
	// imagesType is the resource type of compute images.
	imagesType         ResourceType = "images"
	tenantServiceMutex sync.Mutex
)

// CloudProvider only supports GCE v1/beta Disk APIs. See
// https://github.com/kubernetes-sigs/gcp-compute-persistent-disk-csi-driver/pull/1524
// for how to add GCE alpha Disk support.
type CloudProvider struct {
	service        *compute.Service
	betaService    *computebeta.Service
	alphaService   *computealpha.Service
	credsJSON      []byte
	tokenSource    oauth2.TokenSource
	universeDomain string
	project        string
	zone           string

	zonesCache map[string][]string

	waitForAttachConfig WaitForAttachConfig

	tagsRateLimiter *rate.Limiter

	// convertRateLimiter paces calls to the disk conversion API, so that a large
	// migration does not spend its calls on requests the API would reject for
	// exceeding the per-region rate.
	convertRateLimiter *rate.Limiter

	listInstancesConfig ListInstancesConfig

	TenantInformer tenancy.TenantsInformer
	// tenantServiceMap maintains Compute Services for the default project as well as any tenant projects for any tenant-aware GCE operations
	tenantServiceMap map[string]*compute.Service

	enableHdHA bool
}

var _ GCECompute = &CloudProvider{}

type ConfigFile struct {
	Global ConfigGlobal `gcfg:"global"`
}

type ListInstancesConfig struct {
	Filters []string
}

type WaitForAttachConfig struct {
	// A set of disk types that should use the compute instances.get API instead of the
	// disks.get API. For certain disk types, using the instances.get API is preferred
	// based on the response characteristics of the API.
	UseInstancesAPIForDiskTypes []string
}

func (cfg WaitForAttachConfig) ShouldUseGetInstanceAPI(diskType string) bool {
	return slices.Contains(cfg.UseInstancesAPIForDiskTypes, diskType)
}

type ConfigGlobal struct {
	TokenURL  string `gcfg:"token-url"`
	TokenBody string `gcfg:"token-body"`
	ProjectId string `gcfg:"project-id"`
	Zone      string `gcfg:"zone"`
}

func CreateCloudProvider(ctx context.Context, vendorVersion string, configPath string, computeEndpoint *url.URL, computeEnvironment Environment, waitForAttachConfig WaitForAttachConfig, listInstancesConfig ListInstancesConfig, multiTenancyEnabled bool, failCloseOnAuthError bool) (*CloudProvider, error) {
	configFile, err := readConfig(configPath)
	if err != nil {
		return nil, err
	}
	// At this point configFile could still be nil.
	// Any following code that uses configFile should handle nil pointer gracefully.

	klog.V(2).Infof("Using GCE provider config %+v", configFile)

	credsJSON, tokenSource, universeDomain, err := generateCredentials(ctx, configFile)
	if err != nil {
		return nil, err
	}

	svc, err := createCloudService(ctx, vendorVersion, credsJSON, tokenSource, computeEndpoint, computeEnvironment, failCloseOnAuthError, pollTimeout, universeDomain)
	if err != nil {
		return nil, err
	}
	klog.Infof("Compute endpoint for V1 version: %s", svc.BasePath)

	betasvc, err := createBetaCloudService(ctx, vendorVersion, credsJSON, tokenSource, computeEndpoint, computeEnvironment, failCloseOnAuthError, pollTimeout, universeDomain)
	if err != nil {
		return nil, err
	}
	klog.Infof("Compute endpoint for Beta version: %s", betasvc.BasePath)

	alphasvc, err := createAlphaCloudService(ctx, vendorVersion, credsJSON, tokenSource, computeEndpoint, computeEnvironment, failCloseOnAuthError, pollTimeout, universeDomain)
	if err != nil {
		return nil, err
	}
	klog.Infof("Compute endpoint for Alpha version: %s", alphasvc.BasePath)

	project, zone, err := getProjectAndZone(configFile)
	if err != nil {
		return nil, fmt.Errorf("failed getting Project and Zone: %w", err)
	}

	cp := &CloudProvider{
		service:             svc,
		betaService:         betasvc,
		alphaService:        alphasvc,
		credsJSON:           credsJSON,
		tokenSource:         tokenSource,
		universeDomain:      universeDomain,
		project:             project,
		zone:                zone,
		zonesCache:          make(map[string]([]string)),
		waitForAttachConfig: waitForAttachConfig,
		listInstancesConfig: listInstancesConfig,
		// GCP has a rate limit of 600 requests per minute, restricting
		// here to 8 requests per second.
		tagsRateLimiter: common.NewLimiter(gcpTagsRequestRateLimit, gcpTagsRequestTokenBucketSize, true),
		// GCE allows 375 disk conversion calls per minute per region, restricting
		// here to 5 requests per second.
		convertRateLimiter: common.NewLimiter(gceConvertRequestRateLimit, gceConvertRequestTokenBucketSize, true),
		tenantServiceMap:   make(map[string]*compute.Service),
	}

	if multiTenancyEnabled {
		klog.Info("Setting up multitenancy")
		cfg, err := config.GetConfig()
		if err != nil {
			return nil, fmt.Errorf("failed to get Kubernetes client configuration: %w", err)
		}
		ti, err := tenancy.NewTenantsInformer(multiTenancyEnabled, cfg)
		if err != nil {
			return nil, fmt.Errorf("failed initializing tenant informer: %w", err)
		}
		cp.TenantInformer = ti
		addTenantCallback := func(tenantMeta *tenancy.Metadata, projectZone string) (*computev1.Service, error) {
			klog.Infof("Executing AddFunc callback for tenant: %s (Project: %s)", tenantMeta.TenantName, tenantMeta.ProjectNumber)

			region, err := common.GetRegionFromZones([]string{zone})
			if err != nil {
				klog.Errorf("Error getting region from zone(%s) for tenant %s: %v", zone, tenantMeta.TenantName, err)
				return nil, fmt.Errorf("error getting region from zone(%s): %w", zone, err)
			}

			tenantTokenSource, err := NewTenantTokenSource(tenantMeta, region, configFile.Global.TokenURL, configFile.Global.TokenBody)
			if err != nil {
				klog.Errorf("Error during tenant token source generation for %s: %v", tenantMeta.TenantName, err.Error())
				return nil, fmt.Errorf("error during tenant token source generation: %w", err)
			}

			tenantComputeService, err := createCloudService(ctx, vendorVersion, nil, tenantTokenSource, computeEndpoint, computeEnvironment, failCloseOnAuthError, pollTimeout, universeDomain)
			if err != nil {
				klog.Errorf("Error while creating compute service with tenant identity for %s: %v", tenantMeta.TenantName, err)
				return nil, fmt.Errorf("error while creating compute service with tenant identity: %w", err)
			}
			klog.Infof("Successfully created compute service for tenant %s (Project: %s)", tenantMeta.TenantName, tenantMeta.ProjectNumber)
			return tenantComputeService, nil
		}

		lifecycleHandler := tenancy.TenantLifecycleHandler{
			AddFunc: addTenantCallback,
		}

		err = tenancy.RegisterTenantEventHandlers(
			cp.TenantInformer,
			lifecycleHandler,
			zone,
			cp.tenantServiceMap,
			&tenantServiceMutex,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to register tenant event handlers: %w", err)
		}
	}

	return cp, nil
}

func generateCredentials(ctx context.Context, configFile *ConfigFile) (credsJSON []byte, tokenSource oauth2.TokenSource, universeDomain string, err error) {
	if configFile != nil && configFile.Global.TokenURL != "" && configFile.Global.TokenURL != "nil" {
		tokenSource := NewAltTokenSource(configFile.Global.TokenURL, configFile.Global.TokenBody)
		klog.V(2).Infof("Using AltTokenSource %#v", tokenSource)
		return nil, tokenSource, "", nil
	}

	creds, err := google.FindDefaultCredentials(ctx, compute.CloudPlatformScope, compute.ComputeScope)
	if err != nil {
		return nil, nil, "", err
	}

	if gac, ok := os.LookupEnv("GOOGLE_APPLICATION_CREDENTIALS"); ok {
		klog.V(2).Infof("GOOGLE_APPLICATION_CREDENTIALS env var set %v", gac)
	} else {
		klog.Warningf("GOOGLE_APPLICATION_CREDENTIALS env var not set")
	}

	ud, err := creds.GetUniverseDomain()
	if err != nil {
		return nil, nil, "", fmt.Errorf("failed to get universe domain: %w", err)
	}
	klog.V(2).Infof("Using DefaultCredentials, universe domain: %s", ud)

	return creds.JSON, creds.TokenSource, ud, nil
}

func readConfig(configPath string) (*ConfigFile, error) {
	if configPath == "" {
		return nil, nil
	}

	reader, err := os.Open(configPath)
	if err != nil {
		return nil, fmt.Errorf("couldn't open cloud provider configuration at %s: %w", configPath, err)
	}
	defer reader.Close()

	cfg := &ConfigFile{}
	if err := gcfg.FatalOnly(gcfg.ReadInto(cfg, reader)); err != nil {
		return nil, fmt.Errorf("couldn't read cloud provider configuration at %s: %w", configPath, err)
	}
	return cfg, nil
}

func authOpts(ctx context.Context, credsJSON []byte, tokenSource oauth2.TokenSource, timeout time.Duration) ([]option.ClientOption, error) {
	if len(credsJSON) > 0 {
		return []option.ClientOption{option.WithAuthCredentialsJSON(option.ServiceAccount, credsJSON)}, nil
	}
	client, err := newOauthClient(ctx, tokenSource, timeout)
	if err != nil {
		return nil, err
	}
	return []option.ClientOption{option.WithHTTPClient(client)}, nil
}

var validComponentVersion = regexp.MustCompile(`^[A-Za-z0-9._+-]+$`)

func computeUserAgent(vendorVersion string) string {
	baseUA := fmt.Sprintf("GCE CSI Driver/%s (%s %s)", vendorVersion, runtime.GOOS, runtime.GOARCH)
	if v := strings.TrimSpace(os.Getenv(constants.EnvGKEPDCSIVersion)); v != "" && validComponentVersion.MatchString(v) {
		return fmt.Sprintf("%s gke-pd-csi/%s", baseUA, v)
	}
	return baseUA
}

func createAlphaCloudService(ctx context.Context, vendorVersion string, credsJSON []byte, tokenSource oauth2.TokenSource, computeEndpoint *url.URL, computeEnvironment Environment, failCloseOnAuthError bool, timeout time.Duration, universeDomain string) (*computealpha.Service, error) {
	computeOpts, err := getComputeVersion(ctx, credsJSON, tokenSource, computeEndpoint, computeEnvironment, GCEAPIVersionAlpha, timeout, universeDomain)
	if err != nil {
		klog.Errorf("Failed to get compute endpoint: %s", err)
		if failCloseOnAuthError {
			return nil, err
		}
	}
	service, err := computealpha.NewService(ctx, computeOpts...)
	if err != nil {
		return nil, err
	}
	service.UserAgent = computeUserAgent(vendorVersion)
	return service, nil
}

func createBetaCloudService(ctx context.Context, vendorVersion string, credsJSON []byte, tokenSource oauth2.TokenSource, computeEndpoint *url.URL, computeEnvironment Environment, failCloseOnAuthError bool, timeout time.Duration, universeDomain string) (*computebeta.Service, error) {
	computeOpts, err := getComputeVersion(ctx, credsJSON, tokenSource, computeEndpoint, computeEnvironment, GCEAPIVersionBeta, timeout, universeDomain)
	if err != nil {
		klog.Errorf("Failed to get compute endpoint: %s", err)
		if failCloseOnAuthError {
			return nil, err
		}
	}
	service, err := computebeta.NewService(ctx, computeOpts...)
	if err != nil {
		return nil, err
	}
	service.UserAgent = computeUserAgent(vendorVersion)
	return service, nil
}

func createCloudService(ctx context.Context, vendorVersion string, credsJSON []byte, tokenSource oauth2.TokenSource, computeEndpoint *url.URL, computeEnvironment Environment, failCloseOnAuthError bool, timeout time.Duration, universeDomain string) (*compute.Service, error) {
	computeOpts, err := getComputeVersion(ctx, credsJSON, tokenSource, computeEndpoint, computeEnvironment, GCEAPIVersionV1, timeout, universeDomain)
	if err != nil {
		klog.Errorf("Failed to get compute endpoint: %s", err)
		if failCloseOnAuthError {
			return nil, err
		}
	}
	service, err := compute.NewService(ctx, computeOpts...)
	if err != nil {
		return nil, err
	}
	service.UserAgent = computeUserAgent(vendorVersion)
	return service, nil
}

func getComputeVersion(ctx context.Context, credsJSON []byte, tokenSource oauth2.TokenSource, computeEndpoint *url.URL, computeEnvironment Environment, computeVersion GCEAPIVersion, timeout time.Duration, universeDomain string) ([]option.ClientOption, error) {
	computeOpts, err := authOpts(ctx, credsJSON, tokenSource, timeout)
	if err != nil {
		return nil, err
	}

	if universeDomain != "" {
		computeOpts = append(computeOpts, option.WithUniverseDomain(universeDomain))
	}
	if computeEndpoint != nil {
		computeEnvironmentSuffix := constructComputeEndpointPath(computeEnvironment, computeVersion)
		computeEndpoint.Path = computeEnvironmentSuffix
		endpoint := computeEndpoint.String()
		computeOpts = append(computeOpts, option.WithEndpoint(endpoint))
	}
	return computeOpts, nil
}

func constructComputeEndpointPath(env Environment, version GCEAPIVersion) string {
	prefix := ""
	if env == EnvironmentStaging {
		prefix = fmt.Sprintf("%s_", env)
	}
	return fmt.Sprintf("compute/%s%s/", prefix, version)
}

func createTagValuesClient(ctx context.Context, credsJSON []byte, tokenSource oauth2.TokenSource, universeDomain string) (*rscmgr.TagValuesClient, error) {
	opts, err := authOpts(ctx, credsJSON, tokenSource, pollTimeout)
	if err != nil {
		return nil, err
	}
	opts = append(opts, option.WithEndpoint(fmt.Sprintf("https://%s", resourceManagerHost(universeDomain))))
	return rscmgr.NewTagValuesRESTClient(ctx, opts...)
}

func createTagBindingsClient(ctx context.Context, credsJSON []byte, tokenSource oauth2.TokenSource, location string, universeDomain string) (*rscmgr.TagBindingsClient, error) {
	opts, err := authOpts(ctx, credsJSON, tokenSource, pollTimeout)
	if err != nil {
		return nil, err
	}

	host := resourceManagerHost(universeDomain)
	var endpoint string
	if location != "" {
		endpoint = fmt.Sprintf("https://%s-%s", location, host)
	} else {
		endpoint = fmt.Sprintf("https://%s", host)
	}
	opts = append(opts, option.WithEndpoint(endpoint))
	return rscmgr.NewTagBindingsRESTClient(ctx, opts...)
}

func newOauthClient(ctx context.Context, tokenSource oauth2.TokenSource, timeout time.Duration) (*http.Client, error) {
	if err := wait.PollImmediate(5*time.Second, timeout, func() (bool, error) {
		if _, err := tokenSource.Token(); err != nil {
			klog.Errorf("error fetching initial token: %v", err.Error())
			return false, nil
		}
		return true, nil
	}); err != nil {
		return nil, err
	}

	// Configure custom transport with ResponseHeaderTimeout to ensure hung GCE API
	// socket reads fail fast and release driver volume locks.
	baseTransport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}

	customClient := &http.Client{
		Transport: baseTransport,
	}

	ctxWithClient := context.WithValue(ctx, oauth2.HTTPClient, customClient)
	return oauth2.NewClient(ctxWithClient, tokenSource), nil
}

func getProjectAndZone(config *ConfigFile) (string, string, error) {
	var err error

	var zone string
	if config == nil || config.Global.Zone == "" {
		zone, err = metadata.Zone()
		if err != nil {
			return "", "", err
		}
		klog.V(2).Infof("Using GCP zone from the Metadata server: %q", zone)
	} else {
		zone = config.Global.Zone
		klog.V(2).Infof("Using GCP zone from the local GCE cloud provider config file: %q", zone)
	}

	var projectID string
	if config == nil || config.Global.ProjectId == "" {
		// Project ID is not available from the local GCE cloud provider config file.
		// This could happen if the driver is not running in the master VM.
		// Defaulting to project ID from the Metadata server.
		projectID, err = metadata.ProjectID()
		if err != nil {
			return "", "", err
		}
		klog.V(2).Infof("Using GCP project ID from the Metadata server: %q", projectID)
	} else {
		projectID = config.Global.ProjectId
		klog.V(2).Infof("Using GCP project ID from the local GCE cloud provider config file: %q", projectID)
	}

	return projectID, zone, nil
}

// isGCEError returns true if given error is a googleapi.Error with given
// reason (e.g. "resourceInUseByAnotherResource")
func IsGCEError(err error, reason string) bool {
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) {
		return false
	}

	for _, e := range apiErr.Errors {
		if e.Reason == reason {
			return true
		}
	}
	return false
}

// GCEErrorReason returns the most specific machine readable reason carried by
// a googleapi.Error, or the empty string if err is not one.
//
// The ErrorInfo detail is preferred over the top level error item: the top
// level item often only says "badRequest" or "forbidden", while the detail
// names the actual condition, such as a rate limit or an unsupported
// conversion. Classifying by the top level item alone would treat a rate
// limit that arrives as a 400 the same as a malformed request.
func GCEErrorReason(err error) string {
	var apiErr *googleapi.Error
	if !errors.As(err, &apiErr) {
		return ""
	}
	for _, detail := range apiErr.Details {
		detailMap, ok := detail.(map[string]interface{})
		if !ok {
			continue
		}
		if reason, ok := detailMap["reason"].(string); ok && reason != "" {
			return reason
		}
	}
	for _, errItem := range apiErr.Errors {
		if errItem.Reason != "" {
			return errItem.Reason
		}
	}
	return ""
}

// IsGCENotFoundError returns true if the error is a googleapi.Error with
// notFound reason
func IsGCENotFoundError(err error) bool {
	return IsGCEError(err, "notFound")
}

// IsInvalidError returns true if the error is a googleapi.Error with
// invalid reason
func IsGCEInvalidError(err error) bool {
	return IsGCEError(err, "invalid")
}

// IsSnapshotAlreadyExistsError checks if the error is a snapshot already exists error.
func IsSnapshotAlreadyExistsError(err error) bool {
	return ssAlreadyExistsRegex.MatchString(err.Error())
}

// IsGCPOrgViolationError checks if the error is a GCP organization policy violation error.
func IsGCPOrgViolationError(err error) bool {
	matches := gcpErrorCodeRegex.FindStringSubmatch(err.Error())
	if len(matches) > 1 {
		errorCode := matches[1]
		if slices.Contains(orgPolicyConstraintErrorCodes, errorCode) {
			return true
		}
	}

	return false
}
