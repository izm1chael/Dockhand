package semver

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	mvc "github.com/Masterminds/semver/v3"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/dockhand/dockhand/internal/logging"
)

// Resolver resolves image tags against a semver policy using the registry API.
type Resolver struct {
	// keychain resolves registry credentials. By default it reads the
	// standard Docker config (~/.docker/config.json).
	keychain authn.Keychain
	// tagLister lists the tags published for a repository. It is a field so
	// tests can exercise resolution without talking to a registry.
	tagLister func(context.Context, name.Repository, authn.Keychain) ([]string, error)
}

// NewResolver returns a Resolver using the default Docker keychain for registry auth.
func NewResolver() *Resolver {
	return &Resolver{
		keychain:  authn.DefaultKeychain,
		tagLister: listTags,
	}
}

// NewResolverWithKeychain returns a Resolver that resolves registry
// credentials through keychain. A nil keychain falls back to the default
// Docker keychain, so callers can pass an optional adapter without a check.
func NewResolverWithKeychain(keychain authn.Keychain) *Resolver {
	if keychain == nil {
		keychain = authn.DefaultKeychain
	}
	return &Resolver{
		keychain:  keychain,
		tagLister: listTags,
	}
}

// NewResolverWithAuth returns a Resolver that authenticates to registries with
// the supplied username and password instead of the Docker keychain.
func NewResolverWithAuth(user, pass string) *Resolver {
	return &Resolver{
		keychain:  staticKeychain{auth: &authn.Basic{Username: user, Password: pass}},
		tagLister: listTags,
	}
}

// staticKeychain is an authn.Keychain that returns the same authenticator for
// every registry.
type staticKeychain struct {
	auth authn.Authenticator
}

func (k staticKeychain) Resolve(authn.Resource) (authn.Authenticator, error) {
	return k.auth, nil
}

// imageReference is the parsed form of the image supplied by the caller.
type imageReference struct {
	// repository is the normalized repository used for registry requests.
	repository name.Repository
	// repositoryName preserves the repository spelling from the input image
	// (registry, namespace and repository exactly as written) so resolved
	// references compare equal to the container's image string.
	repositoryName string
	// tag is the tag from the input reference, if any.
	tag string
	// digest is set when the input reference pinned an image by digest.
	digest string
}

// Resolve returns the best matching image tag based on the provided policy.
// image: "postgres:14.1"
// policy: "14.x" or "^14.0"
// Returns: "postgres:14.5" (if 14.5 is latest)
//
// The repository is kept exactly as written in image and only the tag is
// replaced. A variant suffix on the current tag (for example "-alpine" in
// "nginx:1.25-alpine") is preserved: only tags with the same suffix are
// considered.
//
// If image is pinned by digest (repo@sha256:...), the digest is not preserved:
// the policy is resolved against the repository and a tag reference is
// returned. This is logged so the caller can see the pin was replaced.
func (r *Resolver) Resolve(ctx context.Context, image string, policy string) (string, error) {
	constraint, err := parseConstraint(policy)
	if err != nil {
		return "", err
	}

	ref, err := parseImageReference(image)
	if err != nil {
		return "", err
	}

	tags, err := r.tagLister(ctx, ref.repository, r.keychain)
	if err != nil {
		return "", err
	}

	// A tag like "1.25-alpine" is a numeric version plus a variant suffix.
	// Variant tags must only match the same variant (plain "1.25" must not
	// replace "1.25-alpine" and vice versa).
	_, suffix := splitTagVariant(ref.tag)
	tag, err := selectHighestTag(tags, constraint, suffix)
	if err != nil {
		return "", fmt.Errorf(
			"no tags in repository %q match semver policy %q (current tag %q): %w; check the policy and the tags published by the registry",
			ref.repositoryName, policy, ref.tag, err,
		)
	}

	resolved := fmt.Sprintf("%s:%s", ref.repositoryName, tag)
	if ref.digest != "" {
		logging.Get().Warn().
			Str("image", image).
			Str("resolved", resolved).
			Msg("image is pinned by digest; resolved semver policy to a tag reference and the digest will not be preserved")
	}
	return resolved, nil
}

func parseConstraint(policy string) (*mvc.Constraints, error) {
	c, err := mvc.NewConstraint(policy)
	if err != nil {
		return nil, fmt.Errorf("invalid semver policy %q: %w", policy, err)
	}
	return c, nil
}

// parseImageReference validates image and separates the repository spelling
// from the tag/digest.
func parseImageReference(image string) (imageReference, error) {
	ref, err := name.ParseReference(image)
	if err != nil {
		return imageReference{}, fmt.Errorf("invalid image reference %q: %w", image, err)
	}

	repositoryName, tag, digest := splitImageString(image)
	// For "repo" (implicit latest) there is no tag in the raw string; use the
	// parsed identifier so variant handling still sees the effective tag.
	if tag == "" && digest == "" {
		tag = ref.Identifier()
	}

	return imageReference{
		repository:     ref.Context(),
		repositoryName: repositoryName,
		tag:            tag,
		digest:         digest,
	}, nil
}

// splitImageString splits an image reference as written into repository, tag
// and digest. Only the tag/digest are removed; registry and namespace spelling
// are preserved.
func splitImageString(image string) (repository, tag, digest string) {
	repository = image
	if i := strings.Index(repository, "@"); i >= 0 {
		digest = repository[i+1:]
		repository = repository[:i]
	}
	lastSlash := strings.LastIndex(repository, "/")
	if i := strings.LastIndex(repository, ":"); i > lastSlash {
		tag = repository[i+1:]
		repository = repository[:i]
	}
	return repository, tag, digest
}

func parseRepo(image string) (name.Repository, error) {
	ref, err := name.ParseReference(image)
	if err != nil {
		return name.Repository{}, fmt.Errorf("invalid image reference %q: %w", image, err)
	}
	return ref.Context(), nil
}

func listTags(ctx context.Context, repo name.Repository, keychain authn.Keychain) ([]string, error) {
	tags, err := remote.List(repo, remote.WithAuthFromKeychain(keychain), remote.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("failed to list tags for %s: %w", repo.Name(), err)
	}
	return tags, nil
}

// selectHighestTag returns the highest version tag that satisfies constraint
// and has the given variant suffix ("" for plain tags). Tags that cannot be
// parsed are skipped rather than failing the whole resolution.
func selectHighestTag(tags []string, constraint *mvc.Constraints, suffix string) (string, error) {
	type candidate struct {
		version *mvc.Version
		tag     string
	}
	var candidates []candidate
	for _, t := range tags {
		versionPart, tagSuffix := splitTagVariant(t)
		if tagSuffix != suffix {
			continue
		}
		v, ok := parseTagVersion(versionPart)
		if !ok || !constraint.Check(v) {
			continue
		}
		candidates = append(candidates, candidate{version: v, tag: t})
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("no matching versions")
	}
	// Deterministic ordering: by version, then by tag so equal versions
	// always resolve to the same tag regardless of registry order.
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].version.Equal(candidates[j].version) {
			return candidates[i].tag < candidates[j].tag
		}
		return candidates[i].version.LessThan(candidates[j].version)
	})
	return candidates[len(candidates)-1].tag, nil
}

var (
	// Leading numeric version of a tag: "1.25" in "1.25-alpine", "v2" in "v2-slim".
	numericTagPrefix = regexp.MustCompile(`^[vV]?\d+(?:\.\d+)*`)
	// Full semver, optionally v-prefixed, with optional prerelease/build.
	fullTagVersion = regexp.MustCompile(`^[vV]?\d+\.\d+\.\d+([-+][0-9A-Za-z.-]+)?$`)
	// Partial numeric versions like "1.25" (common Docker tags).
	partialTagVersion = regexp.MustCompile(`^[vV]?\d+\.\d+([-+][0-9A-Za-z.-]+)?$`)
	// Single-component numeric versions like "14" (common Docker tags).
	singleTagVersion = regexp.MustCompile(`^[vV]?\d+([-+][0-9A-Za-z.-]+)?$`)
)

// splitTagVariant splits a tag into its numeric version and variant suffix.
// "1.25-alpine" -> ("1.25", "-alpine"); "1.25" -> ("1.25", "").
// A tag without a leading numeric version has no variant: "alpine" ->
// ("alpine", "").
func splitTagVariant(tag string) (version, suffix string) {
	prefix := numericTagPrefix.FindString(tag)
	if prefix == "" {
		return tag, ""
	}
	rest := tag[len(prefix):]
	if strings.HasPrefix(rest, "-") {
		return prefix, rest
	}
	return tag, ""
}

// parseTagVersion parses a Docker tag as a version only when the whole tag is
// version-like. Masterminds' lenient parser would otherwise coerce substrings
// like "alpine3.19" or "sha-256" into versions and deploy the wrong tag.
func parseTagVersion(tag string) (*mvc.Version, bool) {
	if !fullTagVersion.MatchString(tag) && !partialTagVersion.MatchString(tag) && !singleTagVersion.MatchString(tag) {
		return nil, false
	}
	v, err := mvc.NewVersion(tag)
	if err != nil {
		return nil, false
	}
	return v, true
}
