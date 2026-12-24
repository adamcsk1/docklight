package imageupdates

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"golang.org/x/mod/semver"
)

// Docker uses suffixes such as -alpine and -slim for distinct image families.
var prereleaseTag = regexp.MustCompile(`^-(alpha|beta|rc|pre|preview|dev)(\.?[0-9]+)?$`)

// Require a full version. Short aliases such as 3 and 3.2 are moving tags.
func tagVersion(tag string) string {
	v := "v" + strings.TrimPrefix(tag, "v")
	if semver.Canonical(v) != v {
		return ""
	}
	if pre := semver.Prerelease(v); pre != "" && !prereleaseTag.MatchString(pre) {
		return ""
	}
	return v
}

func (c Config) allowsTag(current, tag string) bool {
	if len(tag) > 128 || strings.HasPrefix(tag, "v") != strings.HasPrefix(current, "v") {
		return false
	}
	base, next := tagVersion(current), tagVersion(tag)
	if base == "" || next == "" || semver.Compare(next, base) <= 0 || !c.VersionPrereleases && semver.Prerelease(next) != "" {
		return false
	}
	switch c.VersionScope {
	case "patch":
		return semver.MajorMinor(base) == semver.MajorMinor(next)
	case "minor":
		return semver.Major(base) == semver.Major(next)
	default:
		return true
	}
}

func (c Config) newerTags(current string, tags []string) []string {
	var newer []string
	for _, tag := range tags {
		if c.allowsTag(current, tag) {
			newer = append(newer, tag)
		}
	}
	slices.SortFunc(newer, func(a, b string) int { return semver.Compare(tagVersion(b), tagVersion(a)) })
	return slices.Compact(newer)
}

func (r Registry) tags(ctx context.Context, repo name.Repository, allowed func() bool) ([]string, error) {
	puller, err := remote.NewPuller(append(r.options(ctx), remote.WithPageSize(500), remote.WithRetryStatusCodes())...)
	if err != nil {
		return nil, registryError(err)
	}
	list, err := puller.Lister(ctx, repo)
	if err != nil {
		return nil, registryError(err)
	}
	var tags []string
	for page := 0; list.HasNext(); page++ {
		if page >= 4 || !allowed() {
			return nil, errors.New("version listing incomplete")
		}
		result, err := list.Next(ctx)
		if err != nil {
			return nil, registryError(err)
		}
		if result.Next != "" {
			next, err := url.Parse(result.Next)
			if err != nil || next.Scheme != "https" || next.Host != repo.RegistryStr() || next.User != nil || next.Path != "/v2/"+repo.RepositoryStr()+"/tags/list" {
				return nil, errors.New("unexpected version listing location")
			}
		}
		if len(tags)+len(result.Tags) > 2000 {
			return nil, errors.New("version listing too large")
		}
		tags = append(tags, result.Tags...)
	}
	return tags, nil
}

func (m *Monitor) newerTag(ctx context.Context, ref name.Tag, result Result, allowed func() bool) (string, error) {
	tags, err := m.VersionRegistry.tags(ctx, ref.Context(), allowed)
	if err != nil {
		return "", err
	}
	for i, tag := range m.Config.newerTags(ref.TagStr(), tags) {
		if i >= 5 || !allowed() {
			return "", errors.New("version check incomplete")
		}
		image := ref.Context().Tag(tag).Name()
		_, err := m.VersionRegistry.resolve(ctx, image, result.OS, result.Architecture, result.Variant, false, true)
		if errors.Is(err, errPlatform) {
			continue
		}
		if err != nil {
			return "", err
		}
		return tag, nil
	}
	return "", nil
}

func (m *Monitor) discoverVersions(ctx context.Context, state State, selected []string, throttled map[string]error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	type suggestion struct{ tag, note string }
	cache := map[string]suggestion{}
	lookups := 0
	for _, source := range m.Sources {
		host := state.Hosts[source.ID]
		if host.Error != "" || selected != nil && !slices.Contains(selected, source.ID) {
			continue
		}
		allowed := func() bool {
			return m.workAllowed(ctx) == nil && m.hostAllowed(source.ID, host.NodeID)
		}
		for i := range host.Results {
			result := &host.Results[i]
			if result.Status != "available" && result.Status != "current" {
				continue
			}
			// No candidate can be verified without the deployed 32-bit ARM variant.
			if result.Architecture == "arm" && result.Variant == "" {
				continue
			}
			ref, err := name.NewTag(result.Image, name.WeakValidation)
			if err != nil || ref.Context().Registry.Scheme() != "https" || tagVersion(ref.TagStr()) == "" {
				continue
			}
			if !allowed() {
				break
			}
			key := ref.Name() + "\x00" + resultPlatform(*result)
			found, ok := cache[key]
			if !ok {
				domain := ref.Context().RegistryStr()
				found.note = "Version discovery incomplete"
				if lookups < 32 && throttled[domain] == nil {
					lookups++
					checkCtx, stop := context.WithTimeout(ctx, 15*time.Second)
					tag, err := m.newerTag(checkCtx, ref, *result, allowed)
					stop()
					var status RegistryHTTPError
					if errors.As(err, &status) && status.Status == 429 {
						throttled[domain] = err
					}
					// Count interrupted lookups but never share a host's lost permission.
					if !allowed() {
						break
					}
					if err == nil {
						found = suggestion{tag: tag}
					}
					cache[key] = found
				}
			}
			result.NewerTag, result.VersionNote = found.tag, found.note
		}
	}
}
