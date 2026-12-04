package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// SystemSpec declares the components and dependencies of a multi-repo system.
// +kubebuilder:validation:XValidation:rule="!has(self.components) || self.components.all(c, !has(c.needs) || c.needs.all(n, has(self.dependencies) && self.dependencies.exists(d, d.name == n)))",message="every component needs entry must name an entry in dependencies"
type SystemSpec struct {
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Components []SystemComponent `json:"components,omitempty"`

	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Dependencies []SystemDependency `json:"dependencies,omitempty"`
}

// SystemComponent is one Helm chart in a git repo plus its image.
// +kubebuilder:validation:XValidation:rule="!has(self.extraImages) || !(self.image in self.extraImages)",message="extraImages must not repeat image"
type SystemComponent struct {
	// Name identifies the component in Environment overrides and in needs lists.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// Repo is the GitHub owner/name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`
	// +kubebuilder:validation:XValidation:rule="self.split('/').all(p, p != '.' && p != '..')",message="repo parts must not be . or .."
	Repo string `json:"repo"`
	// ChartPath is the directory of the Helm chart in the repo, relative to its root.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('/') && !self.contains('..')",message="path must be relative and must not contain .."
	ChartPath string `json:"chartPath"`
	// Image is the repository without tag or digest.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=300
	// +kubebuilder:validation:XValidation:rule="!self.contains('@') && !self.split('/')[size(self.split('/')) - 1].contains(':')",message="image must be a repository without tag or digest"
	Image string `json:"image"`
	// DefaultRef is the branch or tag used when the Environment does not pin the component.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	DefaultRef string `json:"defaultRef"`
	// Needs names entries of spec.dependencies.
	// +listType=set
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=63
	// +optional
	Needs []string `json:"needs,omitempty"`
	// Chart renders a chart archive fetched from a URL instead of the chart at
	// chartPath; chartPath then holds the values and template files layered on it.
	// +optional
	Chart *ExternalChart `json:"chart,omitempty"`
	// Values are merged over the chart's values, after chart.valuesFiles. In
	// text, ${stackyard.namespace}, ${stackyard.environment},
	// ${stackyard.commit} and ${stackyard.host} (the preview host) are
	// replaced; use them inside string values. ${stackyard.host} is an error
	// when preview Ingress is off, and so is any other ${stackyard.*}.
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	Values *apiextensionsv1.JSON `json:"values,omitempty"`
	// ExtraImages are further image repositories the chart runs (an init
	// container's, say). Each resolves like image, from the same commit, and
	// every rendered container image of a declared repository is pinned to
	// its digest whatever tag the chart wrote.
	// +listType=set
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=300
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self.all(i, !i.contains('@') && !i.split('/')[size(i.split('/')) - 1].contains(':'))",message="extraImages must be repositories without tag or digest"
	// +optional
	ExtraImages []string `json:"extraImages,omitempty"`
}

// ExternalChart is a packaged chart (.tgz) served over https, such as a Helm
// repository entry. Its URL must match one of the manager's --chart-url-prefix values.
type ExternalChart struct {
	// +kubebuilder:validation:MaxLength=500
	// +kubebuilder:validation:Pattern=`^https://[^\s]+$`
	URL string `json:"url"`
	// ValuesFiles are files under chartPath, merged in order over the chart's
	// defaults like helm's repeated -f.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=200
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self.all(p, !p.startsWith('/') && !p.contains('..'))",message="paths must be relative and must not contain .."
	// +optional
	ValuesFiles []string `json:"valuesFiles,omitempty"`
	// TemplateFiles are path.Match patterns under chartPath; matching files are
	// added to the chart's templates/. A pattern that matches nothing is an error.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=200
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self.all(p, !p.startsWith('/') && !p.contains('..'))",message="patterns must be relative and must not contain .."
	// +optional
	TemplateFiles []string `json:"templateFiles,omitempty"`
}

// SystemDependency declares a dependency and the classes that may satisfy it.
// +kubebuilder:validation:XValidation:rule="self.allowedClasses.exists(c, c == self.defaultClass)",message="defaultClass must be in allowedClasses"
type SystemDependency struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string         `json:"name"`
	Type DependencyType `json:"type"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	DefaultClass string `json:"defaultClass"`
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=253
	AllowedClasses []string `json:"allowedClasses"`
}

// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// System is a team's declaration of a multi-repo system.
type System struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitzero"`

	Spec SystemSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// SystemList is a list of System.
type SystemList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []System `json:"items"`
}

func init() { SchemeBuilder.Register(&System{}, &SystemList{}) }
