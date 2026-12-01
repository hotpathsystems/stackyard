// Package resolve turns an Environment and its System into immutable Revision content.
package resolve

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	v1 "github.com/Jacobbrewer1/stackyard/api/v1alpha1"
)

// ErrResolutionNotImplemented is returned for components that are not pinned
// by commit and imageDigest; ref/PR/tag resolution lands in M3.
var ErrResolutionNotImplemented = errors.New("resolution not implemented: pin commit and imageDigest")

// Literal builds the Revision spec from the literal pins in env. Dependencies
// are out of M2 and are not included.
func Literal(env *v1.Environment, sys *v1.System) (v1.EnvironmentRevisionSpec, error) {
	spec := v1.EnvironmentRevisionSpec{EnvironmentName: env.Name, Trust: env.Spec.Trust}
	for _, c := range sys.Spec.Components {
		o := env.Spec.Components[c.Name]
		if o.Commit == "" || o.ImageDigest == "" {
			return v1.EnvironmentRevisionSpec{}, fmt.Errorf("component %q: %w", c.Name, ErrResolutionNotImplemented)
		}
		spec.Components = append(spec.Components, v1.RevisionComponent{
			Name:        c.Name,
			ChartSource: v1.ChartSource{Repo: c.Repo, Commit: o.Commit, Path: c.ChartPath},
			Image:       v1.RevisionImage{Repository: c.Image, Digest: o.ImageDigest},
		})
	}
	slices.SortFunc(spec.Components, func(a, b v1.RevisionComponent) int { return strings.Compare(a.Name, b.Name) })
	h, err := Hash(spec)
	if err != nil {
		return v1.EnvironmentRevisionSpec{}, err
	}
	spec.Hash = h
	return spec, nil
}

// Hash is the sha256 of the spec's JSON encoding with Hash cleared.
func Hash(spec v1.EnvironmentRevisionSpec) (string, error) {
	spec.Hash = ""
	b, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("marshal spec: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// RevisionName is <environment>-<hash[:10]>, truncated to stay a valid name.
func RevisionName(env, hash string) string {
	if len(env) > 242 {
		env = strings.TrimRight(env[:242], "-.")
	}
	return env + "-" + hash[:10]
}
