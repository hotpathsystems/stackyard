package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// EnvironmentRevisionSpec is the immutable, fully resolved content of an Environment:
// commits and digests only, never tags or branches.
type EnvironmentRevisionSpec struct {
	// +kubebuilder:validation:MinLength=1
	EnvironmentName string `json:"environmentName"`
	Trust           Trust  `json:"trust"`
	// Hash is the sha256 of a version prefix and the JSON encoding of the spec
	// with Hash cleared. The encoding is stable (fixed struct field order,
	// omitempty, sorted lists) but not a formal canonical form.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	Hash string `json:"hash"`

	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Components []RevisionComponent `json:"components,omitempty"`

	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Dependencies []RevisionDependency `json:"dependencies,omitempty"`
}

// RevisionComponent is a component pinned to a chart commit and an image digest.
type RevisionComponent struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name        string        `json:"name"`
	ChartSource ChartSource   `json:"chartSource"`
	Image       RevisionImage `json:"image"`
	// Values are the System's inline values for the component, as written there.
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	// +optional
	Values *apiextensionsv1.JSON `json:"values,omitempty"`
	// +listType=map
	// +listMapKey=repository
	// +kubebuilder:validation:MaxItems=8
	// +optional
	ExtraImages []RevisionImage `json:"extraImages,omitempty"`
}

// ChartSource is the chart of a component: a directory in a repo at an exact commit.
type ChartSource struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`
	// +kubebuilder:validation:XValidation:rule="self.split('/').all(p, p != '.' && p != '..')",message="repo parts must not be . or .."
	Repo string `json:"repo"`
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{40}$`
	Commit string `json:"commit"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:XValidation:rule="!self.startsWith('/') && !self.contains('..')",message="path must be relative and must not contain .."
	Path string `json:"path"`
	// Archive, when set, is the chart rendered; path then holds only the values
	// and template files layered on it.
	// +optional
	Archive *ChartArchive `json:"archive,omitempty"`
}

// ChartArchive is an external chart archive pinned by the digest of its bytes.
type ChartArchive struct {
	// +kubebuilder:validation:MaxLength=500
	// +kubebuilder:validation:Pattern=`^https://[^\s]+$`
	URL string `json:"url"`
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	Digest string `json:"digest"`
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=200
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self.all(p, !p.startsWith('/') && !p.contains('..'))",message="paths must be relative and must not contain .."
	// +optional
	ValuesFiles []string `json:"valuesFiles,omitempty"`
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=200
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self.all(p, !p.startsWith('/') && !p.contains('..'))",message="paths must be relative and must not contain .."
	// +optional
	TemplateFiles []string `json:"templateFiles,omitempty"`
}

// RevisionImage is a component's image, pinned by digest.
type RevisionImage struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=300
	// +kubebuilder:validation:XValidation:rule="!self.contains('@') && !self.split('/')[size(self.split('/')) - 1].contains(':')",message="image must be a repository without tag or digest"
	Repository string `json:"repository"`
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	Digest string `json:"digest"`
}

// RevisionDependency binds a dependency to a class and its binding Secret.
type RevisionDependency struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	ClassName string `json:"className"`
	// BindingSecretName is a Secret name inside the environment namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	BindingSecretName string `json:"bindingSecretName"`
}

// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Environment",type=string,JSONPath=".spec.environmentName"
// +kubebuilder:printcolumn:name="Hash",type=string,JSONPath=".spec.hash"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"

// EnvironmentRevision is an immutable snapshot of what an Environment deploys.
type EnvironmentRevision struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable"
	Spec EnvironmentRevisionSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// EnvironmentRevisionList is a list of EnvironmentRevision.
type EnvironmentRevisionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []EnvironmentRevision `json:"items"`
}

func init() { SchemeBuilder.Register(&EnvironmentRevision{}, &EnvironmentRevisionList{}) }
