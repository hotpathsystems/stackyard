// Command stackyard-manager runs the stackyard controller.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/v1/google"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/apply"
	"github.com/hotpathsystems/stackyard/internal/controller"
	"github.com/hotpathsystems/stackyard/internal/deps"
	"github.com/hotpathsystems/stackyard/internal/deps/external"
	"github.com/hotpathsystems/stackyard/internal/deps/postgres"
	"github.com/hotpathsystems/stackyard/internal/github"
	"github.com/hotpathsystems/stackyard/internal/registry"
	"github.com/hotpathsystems/stackyard/internal/resolve"
)

// RBAC the manager needs for secure metrics. Leader election Lease access is a
// namespaced Role (config/rbac/leader-election-role.yaml), not cluster-wide. Reconciler
// permissions live with the reconciler (internal/controller).
// +kubebuilder:rbac:groups=authentication.k8s.io,resources=tokenreviews,verbs=create
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func main() {
	if err := run(); err != nil {
		slog.Error("stackyard-manager failed", "err", err)
		os.Exit(1)
	}
}

// checkGitHubURL requires https unless insecure is set, so a token is never
// sent in clear text by accident.
func checkGitHubURL(raw string, insecure bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("github-api-url %q is not a valid absolute URL", raw)
	}
	if u.Scheme != "https" && !(insecure && u.Scheme == "http") {
		return fmt.Errorf("github-api-url %q must be https (--allow-insecure-github permits http for tests)", raw)
	}
	return nil
}

// loadToken reads the GitHub token from path ("" means none was asked for).
// The token Secret is optional in the shipped manifest, so a missing or empty
// file means unauthenticated (rate-limited) GitHub access: allowed, but warned
// about, because it is a misconfiguration that otherwise only shows up as 403s.
func loadToken(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path) //nolint:gosec // G304: the operator supplies this path by flag
	switch {
	case errors.Is(err, fs.ErrNotExist):
		slog.Warn("github token file does not exist; GitHub access is unauthenticated and rate limited", "file", path)
		return "", nil
	case err != nil:
		return "", fmt.Errorf("read github token: %w", err)
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		slog.Warn("github token file is empty; GitHub access is unauthenticated and rate limited", "file", path)
	}
	return token, nil
}

// githubAuth picks the GitHub credential: a GitHub App when --github-app-id is
// set (installation tokens minted and renewed by stackyard), otherwise the
// optional static token file.
func githubAuth(apiURL, tokenFile string, appID, installID int64, keyFile string) (github.TokenSource, error) {
	if appID == 0 {
		if installID != 0 || keyFile != "" {
			return nil, errors.New("--github-app-installation-id and --github-app-key-file need --github-app-id")
		}
		token, err := loadToken(tokenFile)
		if err != nil {
			return nil, err
		}
		return github.StaticToken(token), nil
	}
	if tokenFile != "" {
		return nil, errors.New("--github-token-file and --github-app-id are mutually exclusive")
	}
	if installID == 0 || keyFile == "" {
		return nil, errors.New("--github-app-id needs --github-app-installation-id and --github-app-key-file")
	}
	pemBytes, err := os.ReadFile(keyFile) //nolint:gosec // G304: the operator supplies this path by flag
	if err != nil {
		return nil, fmt.Errorf("read github app key: %w", err)
	}
	key, err := github.ParseAppKey(pemBytes)
	if err != nil {
		return nil, err
	}
	app := &github.App{BaseURL: apiURL, AppID: appID, InstallationID: installID, Key: key, HTTP: &http.Client{Timeout: 30 * time.Second}}
	return app.Token, nil
}

// splitList splits a comma-separated flag, trimming spaces and dropping empties.
func splitList(s string) []string {
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// archiveClient returns the external chart client, or nil when no
// --chart-url-prefix is set (a System naming a chart URL then fails to resolve).
func archiveClient(prefixes string) *github.ArchiveClient {
	allowed := splitList(prefixes)
	if len(allowed) == 0 {
		return nil
	}
	return &github.ArchiveClient{HTTP: &http.Client{Timeout: time.Minute}, Allowed: allowed}
}

// previewArgs are the raw --preview-* flag values.
type previewArgs struct {
	Domain, Class, Annotations, ControllerNS, PodLabels string
	Subdomains, Prefixes                                bool
	Pinned                                              string // newline-separated key=value lines
}

// parsePreview checks the --preview-* flags. An empty domain turns previews off.
// Bare annotation keys that let an Ingress inject proxy config, claim other
// hosts or reach other Secrets are refused. A key may still be allowed with an
// exact value through the annotation-values setting.
func parsePreview(a previewArgs) (*apply.Preview, error) {
	if a.Domain == "" {
		if a.Subdomains {
			return nil, errors.New("preview-subdomains needs preview-domain")
		}
		if a.Prefixes {
			return nil, errors.New("preview-prefixes needs preview-domain")
		}
		if a.Pinned != "" {
			return nil, errors.New("preview-ingress-annotation-values needs preview-domain")
		}
		return nil, nil
	}
	if errs := validation.IsDNS1123Subdomain(a.Domain); len(errs) > 0 || !strings.Contains(a.Domain, ".") {
		return nil, fmt.Errorf("preview-domain %q must be a lowercase DNS name with at least two labels and no leading or trailing dot", a.Domain)
	}
	if a.Class == "" || a.ControllerNS == "" || a.PodLabels == "" {
		return nil, errors.New("preview-domain needs preview-ingress-class, preview-controller-namespace and preview-controller-pod-labels")
	}
	pods, err := labels.ConvertSelectorToLabelsMap(a.PodLabels)
	if err != nil {
		return nil, fmt.Errorf("preview-controller-pod-labels: %w", err)
	}
	var keys []string
	if a.Annotations != "" {
		for k := range strings.SplitSeq(a.Annotations, ",") {
			if errs := validation.IsQualifiedName(k); len(errs) > 0 {
				return nil, fmt.Errorf("preview-ingress-annotations: %q: %s", k, strings.Join(errs, "; "))
			}
			if dangerousAnnotation(k) {
				return nil, fmt.Errorf("preview-ingress-annotations: %q lets a team's Ingress escape its host or inject proxy config", k)
			}
			keys = append(keys, k)
		}
	}
	pins, err := parsePinned(a.Pinned)
	if err != nil {
		return nil, err
	}
	for _, k := range keys {
		if _, ok := pins[k]; ok {
			return nil, fmt.Errorf("preview-ingress-annotation-values: %q is also in preview-ingress-annotations; list a key in one of them", k)
		}
	}
	return &apply.Preview{Domain: a.Domain, Class: a.Class, Annotations: keys, Pinned: pins, ControllerNamespace: a.ControllerNS, ControllerPodLabels: pods, Subdomains: a.Subdomains, Prefixes: a.Prefixes}, nil
}

// parsePinned reads newline-separated key=value lines (one line per allowed
// value; values may hold commas, so "," cannot separate them) into key -> values.
// A pinned key may be a dangerous one: the admin approved that exact value.
// Values must already be trimmed, because the comparison trims the Ingress's
// value. One trailing newline (a YAML block scalar) is tolerated. Values come out
// sorted and de-duplicated.
func parsePinned(s string) (map[string][]string, error) {
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil, nil
	}
	pins := map[string][]string{}
	for line := range strings.SplitSeq(s, "\n") {
		k, v, _ := strings.Cut(line, "=")
		if errs := validation.IsQualifiedName(k); len(errs) > 0 {
			return nil, fmt.Errorf("preview-ingress-annotation-values: %q: want key=value, key: %s", line, strings.Join(errs, "; "))
		}
		if v == "" || v != strings.TrimSpace(v) {
			return nil, fmt.Errorf("preview-ingress-annotation-values: %q: value must be non-empty with no leading or trailing whitespace", line)
		}
		pins[k] = append(pins[k], v)
	}
	for k, vs := range pins {
		slices.Sort(vs)
		pins[k] = slices.Compact(vs)
	}
	return pins, nil
}

// previewFlags registers the --preview-* flags on set; the returned func
// parses them once set is parsed.
func previewFlags(set *flag.FlagSet) func() (*apply.Preview, error) {
	var (
		pvDomain      = set.String("preview-domain", "", "wildcard DNS domain for preview Ingresses (<hash>.<domain>); empty turns previews off")
		pvClass       = set.String("preview-ingress-class", "", "ingressClassName preview Ingresses must use")
		pvAnnotations = set.String("preview-ingress-annotations", "", "comma-separated annotation keys preview Ingresses may set")
		pvPinned      = set.String("preview-ingress-annotation-values", "", "newline-separated key=value lines: annotation keys preview Ingresses may set only with that exact value")
		pvCtrlNS      = set.String("preview-controller-namespace", "", "namespace of the ingress controller allowed to reach environment pods")
		pvCtrlPods    = set.String("preview-controller-pod-labels", "", "k=v,... labels selecting the ingress controller pods")
		pvSubdomains  = set.Bool("preview-subdomains", false, "also allow preview Ingress hosts of one DNS label in front of the preview host (<label>.<hash>.<domain>)")
		pvPrefixes    = set.Bool("preview-prefixes", false, "also allow preview Ingress hosts of the form <prefix>-<hash>.<domain>, covered by a *.<domain> wildcard certificate")
	)
	return func() (*apply.Preview, error) {
		return parsePreview(previewArgs{Domain: *pvDomain, Class: *pvClass, Annotations: *pvAnnotations, ControllerNS: *pvCtrlNS, PodLabels: *pvCtrlPods, Subdomains: *pvSubdomains, Prefixes: *pvPrefixes, Pinned: *pvPinned})
	}
}

// dangerousNames are the annotation names (the part after "/") refused outright.
var dangerousNames = []string{"server-alias", "auth-url", "auth-tls-secret", "proxy-ssl-secret", "use-regex"}

// dangerousAnnotation reports ingress-nginx and Traefik annotations that break
// the per-environment host fence or inject proxy config. Any new rule needs a
// row in TestChartRefusesWhatManagerRefuses (names in dangerousNames get one
// automatically). ponytail: a denylist of known keys, duplicated in
// deploy/helm/stackyard/templates/manager.yaml and kept in step by
// TestChartRefusesWhatManagerRefuses; the allowlist in values is the real
// control, this only catches obvious mistakes.
func dangerousAnnotation(key string) bool {
	_, name, _ := strings.Cut(key, "/")
	switch {
	case strings.Contains(key, "snippet"), key == "kubernetes.io/ingress.class",
		strings.HasPrefix(key, "traefik.") && strings.Contains(name, "router"),
		strings.HasPrefix(name, "mirror"):
		return true
	}
	return slices.Contains(dangerousNames, name)
}

func run() error {
	var (
		metricsAddr   = flag.String("metrics-bind-address", ":8443", "address the (TLS, authenticated) metrics endpoint binds to")
		healthAddr    = flag.String("health-probe-bind-address", ":8081", "address the health probe endpoint binds to")
		leaderElect   = flag.Bool("leader-elect", false, "enable leader election")
		maxConcurrent = flag.Int("max-concurrent-reconciles", 4, "concurrent Environment reconciles")
		githubAPI     = flag.String("github-api-url", "https://api.github.com", "GitHub API base URL")
		insecureGH    = flag.Bool("allow-insecure-github", false, "allow a non-https --github-api-url (tests only)")
		githubToken   = flag.String("github-token-file", "", "file holding a GitHub token (optional; not with --github-app-id)")
		ghAppID       = flag.Int64("github-app-id", 0, "authenticate as this GitHub App (with --github-app-installation-id and --github-app-key-file)")
		ghAppInstall  = flag.Int64("github-app-installation-id", 0, "the GitHub App's installation ID")
		ghAppKey      = flag.String("github-app-key-file", "", "file holding the GitHub App's PEM private key")
		quotaPods     = flag.String("env-quota-pods", "50", "ResourceQuota pods per environment namespace")
		quotaCPU      = flag.String("env-quota-requests-cpu", "8", "ResourceQuota requests.cpu per environment namespace")
		quotaMemory   = flag.String("env-quota-requests-memory", "16Gi", "ResourceQuota requests.memory per environment namespace")
		tagTemplate   = flag.String("image-tag-template", resolve.DefaultTagTemplate, "image tag template over .Commit and .ShortCommit")
		resolveWait   = flag.Duration("resolution-timeout", controller.DefaultResolutionTimeout, "how long an image may be missing before Resolved reports ResolutionTimedOut")
		chartURLs     = flag.String("chart-url-prefix", "", "comma-separated https URL prefixes external chart archives may be fetched from (empty: none)")
		allowedRegs   = flag.String("allowed-registries", "ghcr.io,docker.io,index.docker.io,registry.k8s.io,quay.io,gcr.io", "comma-separated registry hosts images may be looked up on")
		registryAuth  = flag.String("registry-auth-file", "", "Docker config JSON with registry credentials (optional; anonymous otherwise)")
		quotaSecrets  = flag.String("env-quota-secrets", "100", "ResourceQuota count/secrets per environment namespace")
		quotaIngress  = flag.String("env-quota-ingresses", "5", "ResourceQuota count/ingresses.networking.k8s.io per environment namespace")
		maxEnvs       = flag.Int("max-environments", controller.DefaultMaxEnvironments, "maximum Environments across all namespaces; later ones report CapacityExceeded")
		depTimeout    = flag.Duration("dependency-timeout", postgres.DefaultTimeout, "how long a dependency may take to provision before DependenciesReady reports DependencyFailed")
	)
	getPreview := previewFlags(flag.CommandLine)
	flag.Parse()
	preview, err := getPreview()
	if err != nil {
		return err
	}
	if *maxConcurrent < 1 {
		return fmt.Errorf("max-concurrent-reconciles (%d) must be >= 1", *maxConcurrent)
	}

	if *maxEnvs < 1 {
		return fmt.Errorf("max-environments (%d) must be >= 1", *maxEnvs)
	}

	if err := checkGitHubURL(*githubAPI, *insecureGH); err != nil {
		return err
	}

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(log)
	ctrl.SetLogger(logr.FromSlogHandler(log.Handler()))

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return fmt.Errorf("add client-go scheme: %w", err)
	}
	if err := v1.AddToScheme(scheme); err != nil {
		return fmt.Errorf("add stackyard scheme: %w", err)
	}

	quota := apply.DefaultQuota()
	for name, v := range map[corev1.ResourceName]string{
		corev1.ResourcePods: *quotaPods, corev1.ResourceRequestsCPU: *quotaCPU,
		corev1.ResourceRequestsMemory: *quotaMemory, "count/secrets": *quotaSecrets,
		"count/ingresses.networking.k8s.io": *quotaIngress,
	} {
		q, err := resource.ParseQuantity(v)
		if err != nil {
			return fmt.Errorf("quota %s=%q: %w", name, v, err)
		}
		quota[name] = q
	}
	if *resolveWait <= 0 {
		return fmt.Errorf("resolution-timeout (%s) must be positive", *resolveWait)
	}
	if *depTimeout <= 0 {
		return fmt.Errorf("dependency-timeout (%s) must be positive", *depTimeout)
	}
	tag, err := resolve.NewTagTemplate(*tagTemplate)
	if err != nil {
		return err
	}
	images := &registry.Client{Observe: controller.ObserveRegistryLookup}
	images.Allowed = splitList(*allowedRegs)
	// The auth file comes first; Google credentials (Workload Identity) are the
	// fallback for *.pkg.dev and gcr.io. Other hosts stay anonymous without
	// touching the metadata server.
	keychains := []authn.Keychain{}
	if *registryAuth != "" {
		kc, warnings, err := registry.KeychainFromFile(*registryAuth)
		if err != nil {
			return err
		}
		for _, w := range warnings {
			slog.Warn("registry auth file", "warning", w)
		}
		keychains = append(keychains, kc)
	}
	images.Keychain = authn.NewMultiKeychain(append(keychains, google.Keychain)...)
	token, err := githubAuth(*githubAPI, *githubToken, *ghAppID, *ghAppInstall, *ghAppKey)
	if err != nil {
		return err
	}

	cfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("get kubeconfig: %w", err)
	}
	// Only objects stackyard created are cached; Secrets are never cached.
	owned, err := labels.NewRequirement(apply.LabelEnvUID, selection.Exists, nil)
	if err != nil {
		return fmt.Errorf("label requirement: %w", err)
	}
	ownedOnly := cache.ByObject{Label: labels.NewSelector().Add(*owned)}
	// Only ceiling ClusterRoles are watched (to wake Environments when one is widened); never the rest of the cluster's RBAC.
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Namespace{}:  ownedOnly,
			&appsv1.Deployment{}: ownedOnly,
			// Guardrails: only ours are cached and watched, never the rest of the cluster's objects.
			&networkingv1.NetworkPolicy{}: ownedOnly,
			&corev1.ResourceQuota{}:       ownedOnly,
			&corev1.LimitRange{}:          ownedOnly,
			&corev1.ServiceAccount{}:      ownedOnly,
			&rbacv1.RoleBinding{}:         ownedOnly,
			&rbacv1.ClusterRole{}:         {Label: labels.SelectorFromSet(labels.Set{v1.LabelCeiling: "true"})},
		}},
		Client: client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}}},
		Metrics: metricsserver.Options{
			BindAddress:    *metricsAddr,
			SecureServing:  true,
			FilterProvider: filters.WithAuthenticationAndAuthorization,
		},
		HealthProbeBindAddress:        *healthAddr,
		LeaderElection:                *leaderElect,
		LeaderElectionReleaseOnCancel: true,
		LeaderElectionID:              "stackyard.stackyard.dev",
	})
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("add healthz: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("add readyz: %w", err)
	}

	rec := &controller.EnvironmentReconciler{
		Client:     mgr.GetClient(),
		APIReader:  mgr.GetAPIReader(),
		Scheme:     scheme,
		RESTMapper: mgr.GetRESTMapper(),
		Recorder:   mgr.GetEventRecorderFor("stackyard"),
		Charts: &github.TarballClient{
			BaseURL: *githubAPI, Token: token, HTTP: &http.Client{Timeout: time.Minute},
			RateLimitRemaining: controller.ObserveRateLimit,
		},
		Archives: archiveClient(*chartURLs),
		Refs: &github.RefClient{
			BaseURL: *githubAPI, Token: token, HTTP: &http.Client{Timeout: 30 * time.Second},
			RateLimitRemaining: controller.ObserveRateLimit,
		},
		Images:            images,
		Tag:               tag,
		ResolutionTimeout: *resolveWait,
		Applier:           &apply.Applier{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Config: cfg, Scheme: scheme, Quota: quota, Preview: preview},
		Providers: deps.Registry{
			v1.DependencyTypePostgres: &postgres.Provider{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Timeout: *depTimeout},
			v1.DependencyTypeExternal: &external.Provider{Reader: mgr.GetAPIReader()},
		},
		DependencyTimeout: *depTimeout,
		Log:               log,
		MaxConcurrent:     *maxConcurrent,
		MaxEnvironments:   *maxEnvs,
	}
	ctx := ctrl.SetupSignalHandler()
	if err := rec.SetupWithManager(ctx, mgr); err != nil {
		return fmt.Errorf("setup environment reconciler: %w", err)
	}
	log.Info("starting manager", "max_concurrent_reconciles", *maxConcurrent)

	return mgr.Start(ctx)
}
