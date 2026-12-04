// Package resolve turns an Environment and its System into immutable Revision content.
package resolve

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"time"

	v1 "github.com/hotpathsystems/stackyard/api/v1alpha1"
	"github.com/hotpathsystems/stackyard/internal/github"
)

// DefaultTagTemplate is the image tag convention: sha-<commit>.
const DefaultTagTemplate = "sha-{{.Commit}}"

var (
	defaultTag = template.Must(template.New("tag").Parse(DefaultTagTemplate))
	tagRE      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
)

// ComponentTimeout bounds the lookups for one component.
const ComponentTimeout = 30 * time.Second

var commitRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// ErrFork means a pull request's head lives in another repository.
var ErrFork = errors.New("pull request head is in a fork")

// ErrUnknownOverride means an Environment pins a component or binds a
// dependency its System doesn't define (usually a typo).
var ErrUnknownOverride = errors.New("not defined by the System")

// UnknownOverrides wraps ErrUnknownOverride, naming the component and
// dependency keys of env that sys doesn't define, except those in known (see
// OverrideKeys). Resolve ignores such keys; which ones are typos is the caller's call.
func UnknownOverrides(env *v1.Environment, sys *v1.System, known []string) error {
	var compNames, depNames []string
	for _, c := range sys.Spec.Components {
		compNames = append(compNames, c.Name)
	}
	for _, d := range sys.Spec.Dependencies {
		depNames = append(depNames, d.Name)
	}
	if u := unknown("components/", env.Spec.Components, compNames, known); u != nil {
		return fmt.Errorf("components %q: %w (it has %q)", u, ErrUnknownOverride, compNames)
	}
	if u := unknown("dependencies/", env.Spec.Dependencies, depNames, known); u != nil {
		return fmt.Errorf("dependencies %q: %w (it has %q)", u, ErrUnknownOverride, depNames)
	}
	return nil
}

// OverrideKeys lists env's component and dependency keys as
// "components/<name>" and "dependencies/<name>", sorted.
func OverrideKeys(env *v1.Environment) []string {
	var out []string
	for k := range env.Spec.Components {
		out = append(out, "components/"+k)
	}
	for k := range env.Spec.Dependencies {
		out = append(out, "dependencies/"+k)
	}
	slices.Sort(out)
	return out
}

// unknown returns the keys of m neither named in defined nor listed in known
// (as prefix+key), sorted.
func unknown[V any](prefix string, m map[string]V, defined, known []string) []string {
	var out []string
	for k := range m {
		if !slices.Contains(defined, k) && !slices.Contains(known, prefix+k) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// ClassError is a dependency whose DependencyClass cannot be used; Reason is
// one of the v1alpha1 ClassNotAllowed, ClassNotFound, ClassTypeMismatch.
type ClassError struct {
	Reason     string
	Dependency string
	Msg        string
}

func (e *ClassError) Error() string { return fmt.Sprintf("dependency %q: %s", e.Dependency, e.Msg) }

// Refs turns refs and pull requests into commits (github.RefClient).
type Refs interface {
	CommitSHA(ctx context.Context, repo, ref string) (string, error)
	PullRequestHead(ctx context.Context, repo string, n int32) (github.PRHead, error)
}

// Images turns repository:tag into a digest (registry.Client).
type Images interface { //nolint:iface // same shape as Archives, different dependency
	Digest(ctx context.Context, imageRef string) (string, error)
}

// Archives pins an external chart archive (github.ArchiveClient).
type Archives interface { //nolint:iface // same shape as Images, different dependency
	Digest(ctx context.Context, url string) (string, error)
}

// Deps are what Resolve needs from the outside world. Refs and Images may be
// nil when everything is pinned by commit and imageDigest; Archives when no
// component uses an external chart.
type Deps struct {
	Refs     Refs
	Images   Images
	Archives Archives
	Tag      *template.Template // image tag template; DefaultTagTemplate when nil
}

// NewTagTemplate parses an image tag template over .Commit and .ShortCommit
// and checks that it renders a valid tag.
func NewTagTemplate(text string) (*template.Template, error) {
	t, err := template.New("tag").Option("missingkey=error").Parse(text)
	if err != nil {
		return nil, fmt.Errorf("parse image tag template: %w", err)
	}
	if _, err := renderTag(t, strings.Repeat("a", 40)); err != nil {
		return nil, err
	}
	return t, nil
}

func renderTag(t *template.Template, commit string) (string, error) {
	var b strings.Builder
	data := struct{ Commit, ShortCommit string }{commit, commit[:7]}
	if err := t.Execute(&b, data); err != nil {
		return "", fmt.Errorf("render image tag: %w", err)
	}
	if !tagRE.MatchString(b.String()) {
		return "", fmt.Errorf("image tag %q is not a valid tag", b.String())
	}
	return b.String(), nil
}

// Resolve builds the Revision spec for env. Per component the commit comes
// from commit, else ref, else pullRequest, else the System's defaultRef; the
// image digest from imageDigest, else the digest of <image>:<tag template>.
// classes holds the DependencyClasses that exist, by name.
//
// It is all-or-nothing: on any failure the error is returned (wrapping the
// client's typed error, ErrFork or a *ClassError) and there is no spec, so a
// branch or tag can never reach a Revision.
func Resolve(ctx context.Context, env *v1.Environment, sys *v1.System, classes map[string]v1.DependencyClass, deps Deps) (v1.EnvironmentRevisionSpec, error) {
	spec := v1.EnvironmentRevisionSpec{EnvironmentName: env.Name, Trust: env.Spec.Trust}
	for _, d := range sys.Spec.Dependencies {
		rd, err := resolveDependency(d, env.Spec.Dependencies[d.Name], classes)
		if err != nil {
			return v1.EnvironmentRevisionSpec{}, err
		}
		spec.Dependencies = append(spec.Dependencies, rd)
	}
	tag := cmp.Or(deps.Tag, defaultTag)
	// ponytail: components resolve one after another; the clients cache, so
	// fan out only if a System with many unpinned components feels slow.
	for _, c := range sys.Spec.Components {
		rc, err := resolveComponent(ctx, c, env.Spec.Components[c.Name], tag, deps)
		if err != nil {
			return v1.EnvironmentRevisionSpec{}, fmt.Errorf("component %q: %w", c.Name, err)
		}
		spec.Components = append(spec.Components, rc)
	}
	slices.SortFunc(spec.Components, func(a, b v1.RevisionComponent) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(spec.Dependencies, func(a, b v1.RevisionDependency) int { return strings.Compare(a.Name, b.Name) })
	h, err := Hash(spec)
	if err != nil {
		return v1.EnvironmentRevisionSpec{}, err
	}
	spec.Hash = h
	return spec, nil
}

func resolveDependency(d v1.SystemDependency, b v1.DependencyBinding, classes map[string]v1.DependencyClass) (v1.RevisionDependency, error) {
	className := cmp.Or(b.ClassName, d.DefaultClass)
	fail := func(reason, format string, args ...any) error {
		return &ClassError{Reason: reason, Dependency: d.Name, Msg: fmt.Sprintf(format, args...)}
	}
	if !slices.Contains(d.AllowedClasses, className) {
		return v1.RevisionDependency{}, fail(v1.ReasonClassNotAllowed, "class %q is not in allowedClasses %v", className, d.AllowedClasses)
	}
	class, ok := classes[className]
	if !ok {
		return v1.RevisionDependency{}, fail(v1.ReasonClassNotFound, "DependencyClass %q not found", className)
	}
	if class.Spec.Type != d.Type {
		return v1.RevisionDependency{}, fail(v1.ReasonClassTypeMismatch, "class %q has type %q, dependency needs %q", className, class.Spec.Type, d.Type)
	}
	return v1.RevisionDependency{Name: d.Name, ClassName: className, BindingSecretName: d.Name + "-binding"}, nil
}

func resolveComponent(ctx context.Context, c v1.SystemComponent, o v1.ComponentOverride, tag *template.Template, deps Deps) (v1.RevisionComponent, error) {
	pins := 0
	for _, set := range []bool{o.Commit != "", o.Ref != "", o.PullRequest != nil} {
		if set {
			pins++
		}
	}
	if pins > 1 {
		return v1.RevisionComponent{}, fmt.Errorf("%w: at most one of commit, ref, pullRequest may be set", github.ErrInvalidRef)
	}
	if !github.ValidRepo(c.Repo) {
		return v1.RevisionComponent{}, fmt.Errorf("%w: repo %q", github.ErrInvalidRef, c.Repo)
	}
	// Each component gets its own budget, so one slow upstream cannot starve the rest.
	ctx, cancel := context.WithTimeout(ctx, ComponentTimeout)
	defer cancel()
	commit := o.Commit
	if commit == "" {
		if deps.Refs == nil {
			return v1.RevisionComponent{}, errors.New("no GitHub client configured")
		}
		var err error
		if o.PullRequest != nil && o.Ref == "" {
			var head github.PRHead
			if head, err = deps.Refs.PullRequestHead(ctx, c.Repo, *o.PullRequest); err == nil {
				if !strings.EqualFold(head.HeadRepo, c.Repo) {
					return v1.RevisionComponent{}, fmt.Errorf("%w: pull request %d head is %q, not %q", ErrFork, *o.PullRequest, head.HeadRepo, c.Repo)
				}
				commit = head.SHA
			}
		} else {
			commit, err = deps.Refs.CommitSHA(ctx, c.Repo, cmp.Or(o.Ref, c.DefaultRef))
		}
		if err != nil {
			return v1.RevisionComponent{}, err
		}
	}
	if !commitRE.MatchString(commit) {
		return v1.RevisionComponent{}, fmt.Errorf("%w: commit %q is not 40 hex characters", github.ErrInvalidRef, commit)
	}
	lookup := func(repo string) (string, error) {
		if deps.Images == nil {
			return "", errors.New("no registry client configured")
		}
		t, err := renderTag(tag, commit)
		if err != nil {
			return "", err
		}
		return deps.Images.Digest(ctx, repo+":"+t)
	}
	digest := o.ImageDigest
	if digest == "" {
		var err error
		if digest, err = lookup(c.Image); err != nil {
			return v1.RevisionComponent{}, err
		}
	}
	rc := v1.RevisionComponent{
		Name:        c.Name,
		ChartSource: v1.ChartSource{Repo: c.Repo, Commit: commit, Path: c.ChartPath},
		Image:       v1.RevisionImage{Repository: c.Image, Digest: digest},
		Values:      c.Values,
	}
	for _, repo := range slices.Sorted(slices.Values(c.ExtraImages)) {
		d, err := lookup(repo)
		if err != nil {
			return v1.RevisionComponent{}, err
		}
		rc.ExtraImages = append(rc.ExtraImages, v1.RevisionImage{Repository: repo, Digest: d})
	}
	if ch := c.Chart; ch != nil {
		if deps.Archives == nil {
			return v1.RevisionComponent{}, fmt.Errorf("%w: chart.url needs the manager flag --chart-url-prefix (Helm value chartUrlPrefixes), which is unset", github.ErrInvalidRef)
		}
		d, err := deps.Archives.Digest(ctx, ch.URL)
		if err != nil {
			return v1.RevisionComponent{}, err
		}
		rc.ChartSource.Archive = &v1.ChartArchive{URL: ch.URL, Digest: d, ValuesFiles: ch.ValuesFiles, TemplateFiles: ch.TemplateFiles}
	}
	return rc, nil
}

// hashVersion prefixes the hashed bytes. Bump it if the encoding ever has to
// change on purpose, so old and new hashes cannot collide.
const hashVersion = "stackyard-revision-v1\n"

// Hash is the sha256 of hashVersion and the spec's JSON encoding with Hash
// cleared. The encoding is deterministic (struct field order, omitempty, and
// Resolve sorts the lists) but is not a formal canonical JSON; changing the
// types therefore changes hashes, which re-creates Revisions.
func Hash(spec v1.EnvironmentRevisionSpec) (string, error) {
	spec.Hash = ""
	b, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("marshal spec: %w", err)
	}
	sum := sha256.Sum256(append([]byte(hashVersion), b...))
	return hex.EncodeToString(sum[:]), nil
}

// RevisionName is <environment>-<hash[:10]>, truncated to stay a valid name.
func RevisionName(env, hash string) string {
	if len(env) > 242 {
		env = strings.TrimRight(env[:242], "-.")
	}
	return env + "-" + hash[:10]
}
