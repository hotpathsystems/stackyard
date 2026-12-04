package render

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
)

// AllowedKinds is the explicit allowlist of "apiVersion/Kind". Everything
// else, including every cluster-scoped kind, is rejected, except the RBAC kinds
// of rbacKinds that a ChartPolicy allows. config/rbac/env-apply-clusterrole.yaml
// must grant exactly these.
var AllowedKinds = map[string]bool{
	"apps/v1/Deployment":                     true,
	"apps/v1/StatefulSet":                    true,
	"v1/Service":                             true,
	"v1/ConfigMap":                           true,
	"v1/Secret":                              true,
	"v1/PersistentVolumeClaim":               true,
	"batch/v1/Job":                           true,
	"batch/v1/CronJob":                       true,
	"policy/v1/PodDisruptionBudget":          true,
	"autoscaling/v2/HorizontalPodAutoscaler": true,
}

// PreviewIngressKind is allowed only when the cluster turns preview Ingress on
// (Input.Preview.Host), and then only within validateIngress's fence.
const PreviewIngressKind = "networking.k8s.io/v1/Ingress"

// previewPathRE is the path charset a preview Ingress may route: no regex,
// quoting or config syntax for the ingress controller to interpret.
var previewPathRE = regexp.MustCompile(`^/[A-Za-z0-9._~/%-]*$`)

// rbacKinds are the kinds a ChartPolicy can allow, by "apiVersion/Kind".
var rbacKinds = map[string]v1.ChartKind{
	"v1/ServiceAccount":                               v1.ChartKindServiceAccount,
	"rbac.authorization.k8s.io/v1/Role":               v1.ChartKindRole,
	"rbac.authorization.k8s.io/v1/RoleBinding":        v1.ChartKindRoleBinding,
	"rbac.authorization.k8s.io/v1/ClusterRole":        v1.ChartKindClusterRole,
	"rbac.authorization.k8s.io/v1/ClusterRoleBinding": v1.ChartKindClusterRoleBinding,
}

// reservedRoleBindings and reservedClusterSuffixes are the names the manager
// uses for the apply identity's own grants; a chart may not take them over.
var (
	reservedRoleBindings    = []string{"stackyard-apply", "stackyard-sa", "stackyard-rbac", "stackyard-ceiling"}
	reservedClusterSuffixes = []string{"ceiling", "rbac-writer"}
)

const aggregatePrefix = "rbac.authorization.k8s.io/aggregate-to-"

// podSpecPath locates the PodSpec in the kinds that carry one.
var podSpecPath = map[string][]string{
	"apps/v1/Deployment":  {"spec", "template", "spec"},
	"apps/v1/StatefulSet": {"spec", "template", "spec"},
	"batch/v1/Job":        {"spec", "template", "spec"},
	"batch/v1/CronJob":    {"spec", "jobTemplate", "spec", "template", "spec"},
}

// applyServiceAccount is the ServiceAccount stackyard applies as; charts must
// not run pods under it (keep in sync with internal/apply.ApplyServiceAccount).
const applyServiceAccount = "stackyard-apply"

var pinnedRE = regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)

// Rule is the stable identifier of a guardrail.
type Rule string

// The guardrails validate enforces.
const (
	RuleMissingType           Rule = "missing-type"
	RuleListKind              Rule = "list-kind"
	RuleMissingName           Rule = "missing-name"
	RuleHelmHook              Rule = "helm-hook"
	RuleKindNotAllowed        Rule = "kind-not-allowed"
	RuleNamespace             Rule = "namespace"
	RuleServiceType           Rule = "service-type"
	RuleServiceExternalIps    Rule = "service-external-ips"
	RuleServiceLoadBalancerIP Rule = "service-load-balancer-ip"
	RuleSecretSaToken         Rule = "secret-sa-token"
	RuleSecretSaAnnotation    Rule = "secret-sa-annotation"
	RulePvcField              Rule = "pvc-field"
	RulePodSpec               Rule = "pod-spec"
	RuleHostNetwork           Rule = "host-network"
	RuleHostPid               Rule = "host-pid"
	RuleHostIpc               Rule = "host-ipc"
	RuleApplyServiceAccount   Rule = "apply-service-account"
	RuleHostPath              Rule = "host-path"
	RuleProjectedSaToken      Rule = "projected-sa-token"
	RuleHostPort              Rule = "host-port"
	RuleImageUnpinned         Rule = "image-unpinned"
	RulePrivileged            Rule = "privileged"
	RulePrivilegeEscalation   Rule = "privilege-escalation"
	RuleCapabilities          Rule = "capabilities"
	RuleClusterPrefix         Rule = "cluster-prefix"
	RuleAggregationRule       Rule = "aggregation-rule"
	RuleAggregateLabel        Rule = "aggregate-label"
	RuleRbacInvalid           Rule = "rbac-invalid"
	RuleRoleRef               Rule = "role-ref"
	RuleReservedName          Rule = "reserved-name"
	RuleSubject               Rule = "subject"
	RuleIngressInvalid        Rule = "ingress-invalid"
	RuleIngressClass          Rule = "ingress-class"
	RuleIngressDefaultBackend Rule = "ingress-default-backend"
	RuleIngressHost           Rule = "ingress-host"
	RuleIngressTLSHost        Rule = "ingress-tls-host"
	RuleIngressBackend        Rule = "ingress-backend"
	RuleIngressPath           Rule = "ingress-path"
	RuleIngressAnnotation     Rule = "ingress-annotation"
	RuleCustomKind            Rule = "custom-kind"
	RuleCustomKindGrant       Rule = "custom-kind-grant"
)

// Violation is one guardrail an object broke. Rule is a stable identifier,
// Detail a sentence for the team that owns the chart.
type Violation struct {
	Rule   Rule
	Kind   string // group/version/Kind
	Name   string
	Detail string
}

func (v Violation) String() string { return fmt.Sprintf("%s %q: %s", v.Kind, v.Name, v.Detail) }

// validate returns every guardrail violation in o and defaults an empty
// metadata.namespace to ns.
func validate(o *unstructured.Unstructured, in Input) []Violation {
	ns := in.Namespace
	gvk := o.GroupVersionKind()
	key := gvkKey(gvk)
	var v []Violation
	add := func(rule Rule, format string, a ...any) {
		v = append(v, Violation{Rule: rule, Kind: key, Name: o.GetName(), Detail: fmt.Sprintf(format, a...)})
	}

	switch {
	case gvk.Kind == "" || gvk.Version == "":
		add(RuleMissingType, "missing apiVersion or kind")
		return v
	case gvk.Kind == "List":
		add(RuleListKind, "List kinds are not allowed")
		return v
	case o.GetName() == "":
		add(RuleMissingName, "missing metadata.name")
	}
	if _, ok := o.GetAnnotations()["helm.sh/hook"]; ok {
		add(RuleHelmHook, "helm hooks are not allowed")
	}
	rbac, isRBAC := rbacKinds[key]
	isIngress := key == PreviewIngressKind
	custom, isCustom := in.Custom[key]
	switch {
	case isCustom && custom.Unusable != "":
		add(RuleKindNotAllowed, "%s", custom.Unusable)
		return v
	case isIngress && in.Preview.Host == "":
		add(RuleKindNotAllowed, "Ingress is not allowed: preview Ingress is not enabled on this cluster")
		return v
	case isRBAC && !slices.Contains(in.AllowRBAC, rbac):
		add(RuleKindNotAllowed, "%s not allowed for System %s; ask your platform admin to add it to a ChartPolicy", rbac, in.System)
		return v
	case !isRBAC && !isIngress && !isCustom && !AllowedKinds[key]:
		add(RuleKindNotAllowed, "kind is not allowed (not on the allowlist, or cluster-scoped)")
		return v
	}
	if rbac == v1.ChartKindClusterRole || rbac == v1.ChartKindClusterRoleBinding {
		o.SetNamespace("") // cluster-scoped; helm tolerates a stray namespace
	} else {
		switch got := o.GetNamespace(); got {
		case "":
			o.SetNamespace(ns)
		case ns:
		default:
			add(RuleNamespace, "metadata.namespace %q is not the environment namespace %q", got, ns)
		}
	}
	if isRBAC {
		v = append(v, validateRBAC(o, key, rbac, ns, in.Custom, in.BindableClusterRoles)...)
	}
	if isCustom {
		v = append(v, validateCustom(o, key, custom, in)...)
	}
	switch key {
	case "v1/Service":
		if t, _, _ := unstructured.NestedString(o.Object, "spec", "type"); t != "" && t != string(corev1.ServiceTypeClusterIP) {
			add(RuleServiceType, "Service type %q is not allowed (only ClusterIP)", t)
		}
		if ips, _, _ := unstructured.NestedSlice(o.Object, "spec", "externalIPs"); len(ips) > 0 {
			add(RuleServiceExternalIps, "Service externalIPs are not allowed")
		}
		if _, found, _ := unstructured.NestedString(o.Object, "spec", "loadBalancerIP"); found {
			add(RuleServiceLoadBalancerIP, "Service loadBalancerIP is not allowed")
		}
	case "v1/Secret":
		if t, _, _ := unstructured.NestedString(o.Object, "type"); t == string(corev1.SecretTypeServiceAccountToken) {
			add(RuleSecretSaToken, "Secrets of type %s are not allowed", corev1.SecretTypeServiceAccountToken)
		}
		if _, ok := o.GetAnnotations()[corev1.ServiceAccountNameKey]; ok {
			add(RuleSecretSaAnnotation, "annotation %s is not allowed", corev1.ServiceAccountNameKey)
		}
	case "v1/PersistentVolumeClaim":
		for _, f := range []string{"volumeName", "dataSource", "dataSourceRef"} {
			if _, found, _ := unstructured.NestedFieldNoCopy(o.Object, "spec", f); found {
				add(RulePvcField, "PersistentVolumeClaim spec.%s is not allowed", f)
			}
		}
	}
	if isIngress {
		v = append(v, validateIngress(o, key, in.Preview)...)
	}
	if path, ok := podSpecPath[key]; ok {
		m, found, err := unstructured.NestedMap(o.Object, path...)
		var ps corev1.PodSpec
		if err == nil && found {
			err = runtime.DefaultUnstructuredConverter.FromUnstructured(m, &ps)
		}
		if err != nil {
			add(RulePodSpec, "invalid pod spec: %v", err)
		} else {
			v = append(v, validatePodSpec(key, o.GetName(), &ps)...)
		}
	}
	return v
}

// allows reports whether an Ingress rule or TLS host is within the fence: Host
// itself or, with Subdomains, exactly one DNS label in front of it or, with
// Prefixes, Host's first label with "<p>-" in front (a valid DNS label as a
// whole, so a *.<domain> wildcard covers it). Preview labels have no dot
// (apply.PreviewLabel), so that is never another environment's host.
// config/policy/preview-ingress-vap.yaml checks the same.
func (p PreviewInput) allows(h string) bool {
	label, ok := strings.CutSuffix(h, "."+p.Host)
	if h == p.Host || p.Subdomains && ok && len(validation.IsDNS1123Label(label)) == 0 {
		return true
	}
	pl, _, _ := strings.Cut(p.Host, ".")
	first, ok := strings.CutSuffix(h, p.Host[len(pl):])
	return p.Prefixes && ok && strings.HasSuffix(first, "-"+pl) && len(validation.IsDNS1123Label(first)) == 0
}

// validateIngress fences a preview Ingress to the environment's one host (and,
// with Subdomains, one label under it) and the cluster's class: no catch-all,
// no other host, and no controller-specific annotation or path syntax beyond
// the allowlist.
func validateIngress(o *unstructured.Unstructured, kind string, p PreviewInput) []Violation {
	want := fmt.Sprintf("%q", p.Host)
	if p.Subdomains {
		want += " or one DNS label in front of it"
	}
	if p.Prefixes {
		want += " or a prefix joined to its first label with a hyphen"
	}
	var v []Violation
	add := func(rule Rule, format string, a ...any) {
		v = append(v, Violation{Rule: rule, Kind: kind, Name: o.GetName(), Detail: fmt.Sprintf(format, a...)})
	}
	for k, val := range o.GetAnnotations() {
		// Pinned values are compared trimmed (a YAML block scalar ends in a newline);
		// the policy does the same with CEL trim().
		pins := p.Pinned[k]
		switch {
		case slices.Contains(p.Annotations, k), slices.Contains(pins, strings.TrimSpace(val)):
		case len(pins) == 0:
			add(RuleIngressAnnotation, "annotation %q is not allowed on a preview Ingress (allowed: %q)", k, p.Annotations)
		default:
			add(RuleIngressAnnotation, "annotation %q must equal one of its pinned values %q (got %q)", k, pins, val)
		}
	}
	var ing networkingv1.Ingress
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &ing); err != nil {
		add(RuleIngressInvalid, "invalid Ingress: %v", err)
		return v
	}
	s := ing.Spec
	if s.IngressClassName == nil || *s.IngressClassName != p.Class {
		add(RuleIngressClass, "spec.ingressClassName must be %q", p.Class)
	}
	if s.DefaultBackend != nil {
		add(RuleIngressDefaultBackend, "spec.defaultBackend is not allowed (it catches every host)")
	}
	if len(s.Rules) == 0 {
		add(RuleIngressHost, "needs a rule for host %q", p.Host)
	}
	for _, r := range s.Rules {
		if !p.allows(r.Host) {
			add(RuleIngressHost, "host %q is not this environment's preview host %s", r.Host, want)
		}
		if r.HTTP == nil {
			continue
		}
		for _, path := range r.HTTP.Paths {
			if path.Backend.Service == nil || path.Backend.Resource != nil {
				add(RuleIngressBackend, "path %q must route to a Service", path.Path)
			}
			if path.PathType == nil || (*path.PathType != networkingv1.PathTypePrefix && *path.PathType != networkingv1.PathTypeExact) {
				add(RuleIngressPath, "path %q needs pathType Prefix or Exact", path.Path)
			}
			if !previewPathRE.MatchString(path.Path) {
				add(RuleIngressPath, "path %q must match %s", path.Path, previewPathRE)
			}
		}
	}
	for _, t := range s.TLS {
		for _, h := range t.Hosts {
			if !p.allows(h) {
				add(RuleIngressTLSHost, "tls host %q is not this environment's preview host %s", h, want)
			}
		}
	}
	return v
}

func validatePodSpec(kind, name string, ps *corev1.PodSpec) []Violation {
	var v []Violation
	add := func(rule Rule, format string, a ...any) {
		v = append(v, Violation{Rule: rule, Kind: kind, Name: name, Detail: fmt.Sprintf(format, a...)})
	}
	if ps.HostNetwork {
		add(RuleHostNetwork, "hostNetwork is not allowed")
	}
	if ps.HostPID {
		add(RuleHostPid, "hostPID is not allowed")
	}
	if ps.HostIPC {
		add(RuleHostIpc, "hostIPC is not allowed")
	}
	if ps.ServiceAccountName == applyServiceAccount || ps.DeprecatedServiceAccount == applyServiceAccount {
		add(RuleApplyServiceAccount, "pods may not run as the %s ServiceAccount", applyServiceAccount)
	}
	for _, vol := range ps.Volumes {
		if vol.HostPath != nil {
			add(RuleHostPath, "hostPath volume %q is not allowed", vol.Name)
		}
		if vol.Projected != nil {
			for _, src := range vol.Projected.Sources {
				if src.ServiceAccountToken != nil {
					add(RuleProjectedSaToken, "projected serviceAccountToken volume %q is not allowed", vol.Name)
				}
			}
		}
	}
	var cs []corev1.Container
	cs = append(cs, ps.InitContainers...)
	cs = append(cs, ps.Containers...)
	for _, c := range cs {
		for _, p := range c.Ports {
			if p.HostPort != 0 {
				add(RuleHostPort, "container %q uses hostPort %d", c.Name, p.HostPort)
			}
		}
		if !pinnedRE.MatchString(c.Image) {
			add(RuleImageUnpinned, "container %q image %q is not pinned by @sha256 digest", c.Name, c.Image)
		}
		if sc := c.SecurityContext; sc != nil {
			if sc.Privileged != nil && *sc.Privileged {
				add(RulePrivileged, "container %q is privileged", c.Name)
			}
			if sc.AllowPrivilegeEscalation != nil && *sc.AllowPrivilegeEscalation {
				add(RulePrivilegeEscalation, "container %q allows privilege escalation", c.Name)
			}
			if sc.Capabilities != nil && len(sc.Capabilities.Add) > 0 {
				add(RuleCapabilities, "container %q adds capabilities %v", c.Name, sc.Capabilities.Add)
			}
		}
	}
	return v
}

// validateCustom evaluates every rule of a custom kind against the object and
// reports all that fail.
func validateCustom(o *unstructured.Unstructured, key string, k CustomKind, in Input) []Violation {
	vars := map[string]any{
		"object": o.Object, "environment": in.Environment,
		"system": in.System, "previewHost": in.Preview.Host, "previewDomain": in.Preview.Domain,
	}
	var v []Violation
	for i, r := range k.rules {
		ok, err := evalBool(r.prog, vars)
		switch {
		case err != nil:
			v = append(v, Violation{RuleCustomKind, key, o.GetName(), fmt.Sprintf("rule %d (%s) could not be evaluated: %v", i, r.Message, err)})
		case !ok:
			v = append(v, Violation{RuleCustomKind, key, o.GetName(), r.Message})
		}
	}
	walkApplySA(o.Object, "", func(path string) {
		v = append(v, Violation{RuleApplyServiceAccount, key, o.GetName(), fmt.Sprintf("pods may not run as the %s ServiceAccount (%s)", applyServiceAccount, path)})
	})
	return v
}

// walkApplySA calls found with the path of every serviceAccountName or
// serviceAccount field set to the apply identity, wherever it nests.
func walkApplySA(n any, path string, found func(path string)) {
	switch n := n.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(n)) { // sorted: a stable condition message
			c := n[k]
			p := strings.TrimPrefix(path+"."+k, ".")
			if s, _ := c.(string); s == applyServiceAccount && (k == "serviceAccountName" || k == "serviceAccount") {
				found(p)
			}
			walkApplySA(c, p, found)
		}
	case []any:
		for i, c := range n {
			walkApplySA(c, fmt.Sprintf("%s[%d]", path, i), found)
		}
	}
}

// validateRoleGrants refuses a chart Role or ClusterRole that names the group
// of a fenced custom kind (or "*"): the apply identity's ceiling must grant
// those kinds, so such a role could hand pods unfenced write access to them.
func validateRoleGrants(o *unstructured.Unstructured, key string, custom map[string]CustomKind) []Violation {
	if len(custom) == 0 {
		return nil
	}
	fenced := map[string]bool{}
	for k := range custom {
		if gvk, ok := v1.ParseCustomKind(k); ok {
			fenced[gvk.Group] = true
		}
	}
	rules, _, _ := unstructured.NestedSlice(o.Object, "rules")
	var v []Violation
	seen := map[string]bool{}
	for _, r := range rules {
		m, _ := r.(map[string]any)
		groups, _ := m["apiGroups"].([]any)
		for _, g := range groups {
			g, _ := g.(string)
			if (g == "*" || fenced[g]) && !seen[g] {
				seen[g] = true
				v = append(v, Violation{RuleCustomKindGrant, key, o.GetName(), fmt.Sprintf("rules may not grant %s: its kinds are fenced by a ChartPolicy", g)})
			}
		}
	}
	return v
}

// validateRBAC applies the ChartPolicy rules (docs/writing-charts.md#what-gets-refused) to
// one RBAC object. How much a Role may grant is not checked here: the apply
// identity's ceiling bounds it when it is applied.
func validateRBAC(o *unstructured.Unstructured, key string, kind v1.ChartKind, ns string, custom map[string]CustomKind, bindable []string) []Violation {
	var v []Violation
	add := func(rule Rule, format string, a ...any) {
		v = append(v, Violation{Rule: rule, Kind: key, Name: o.GetName(), Detail: fmt.Sprintf(format, a...)})
	}
	prefix := ns + "-"
	switch kind {
	case v1.ChartKindServiceAccount:
		if o.GetName() == applyServiceAccount {
			add(RuleApplyServiceAccount, "ServiceAccount may not be named %s", applyServiceAccount)
		}
	case v1.ChartKindRole, v1.ChartKindClusterRole:
		v = append(v, validateRoleGrants(o, key, custom)...)
		if kind != v1.ChartKindClusterRole {
			break
		}
		if !strings.HasPrefix(o.GetName(), prefix) {
			add(RuleClusterPrefix, "name must start with the environment's clusterPrefix %q", prefix)
		}
		if _, found, _ := unstructured.NestedFieldNoCopy(o.Object, "aggregationRule"); found {
			add(RuleAggregationRule, "aggregationRule is not allowed")
		}
		for k := range o.GetLabels() {
			if strings.HasPrefix(k, aggregatePrefix) {
				add(RuleAggregateLabel, "label %s is not allowed: it would add rules to a built-in role", k)
			}
		}
	case v1.ChartKindRoleBinding, v1.ChartKindClusterRoleBinding:
		var rb rbacv1.RoleBinding // ClusterRoleBinding has the same roleRef and subjects
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(o.Object, &rb); err != nil {
			add(RuleRbacInvalid, "invalid %s: %v", kind, err)
			return v
		}
		ref := rb.RoleRef
		clusterRef := ref.Kind == "ClusterRole" && strings.HasPrefix(ref.Name, prefix)
		switch {
		case kind == v1.ChartKindRoleBinding && ref.Kind == "Role":
		case clusterRef:
		case kind == v1.ChartKindRoleBinding && ref.Kind == "ClusterRole" && slices.Contains(bindable, ref.Name): // namespaced: the grant stays in this namespace
		case kind == v1.ChartKindRoleBinding:
			add(RuleRoleRef, "roleRef must be a Role in the environment namespace, a ClusterRole named with the clusterPrefix %q, or a ClusterRole a ChartPolicy lists in bindableClusterRoles", prefix)
		default:
			add(RuleRoleRef, "roleRef must be a ClusterRole named with the clusterPrefix %q", prefix)
		}
		if kind == v1.ChartKindRoleBinding && slices.Contains(reservedRoleBindings, o.GetName()) {
			add(RuleReservedName, "RoleBinding name %q is reserved", o.GetName())
		}
		if kind == v1.ChartKindClusterRoleBinding {
			if !strings.HasPrefix(o.GetName(), prefix) {
				add(RuleClusterPrefix, "name must start with the environment's clusterPrefix %q", prefix)
			}
			for _, s := range reservedClusterSuffixes {
				if o.GetName() == prefix+s {
					add(RuleReservedName, "ClusterRoleBinding name %q is reserved", o.GetName())
				}
			}
		}
		for _, s := range rb.Subjects {
			if s.Kind != "ServiceAccount" || s.Namespace != ns {
				add(RuleSubject, "subject %s %q must be a ServiceAccount in the environment namespace %q", s.Kind, s.Name, ns)
			}
		}
	}
	return v
}
