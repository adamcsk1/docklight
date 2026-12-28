package imageupdates

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"sort"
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

func sameListing(u *url.URL, host, path string) bool {
	return u.Scheme == "https" && u.Host == host && u.User == nil && u.EscapedPath() == path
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
			if err != nil || !sameListing(next, repo.RegistryStr(), "/v2/"+repo.RepositoryStr()+"/tags/list") {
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

func rotateAfter(keys []string, after string) []string {
	slices.Sort(keys)
	start := sort.Search(len(keys), func(i int) bool { return keys[i] > after })
	return append(keys[start:], keys[:start]...)
}

func (m *Monitor) discoverVersions(ctx context.Context, state State, selected []string, throttled map[string]error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	type target struct {
		host, node string
		result     *Result
	}
	type lookup struct {
		ref     name.Tag
		targets []target
	}
	byImage := map[string]*lookup{}
	domainsByHost := map[string]map[string]bool{}
	var queue []string
	for _, source := range m.Sources {
		if selected != nil && !slices.Contains(selected, source.ID) {
			continue
		}
		host := state.Hosts[source.ID]
		if host.Error != "" {
			// A missing snapshot cannot tell us which registries the host stopped using.
			domainsByHost[source.ID] = m.versionDomains[source.ID]
			continue
		}
		domainsByHost[source.ID] = map[string]bool{}
		for i := range host.Results {
			result := &host.Results[i]
			if result.Status == "untracked" {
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
			// A failed configured-tag check still identifies a registry in use.
			domainsByHost[source.ID][ref.Context().RegistryStr()] = true
			if result.Status != "available" && result.Status != "current" {
				continue
			}
			key := ref.Name() + "\x00" + result.Platform()
			item := byImage[key]
			if item == nil {
				item = &lookup{ref: ref}
				byImage[key] = item
				queue = append(queue, key)
			}
			item.targets = append(item.targets, target{source.ID, host.NodeID, result})
			result.VersionNote = "Version discovery incomplete"
		}
	}
	// Each registry resumes independently after a 429. Rotate registries too
	// so a large one cannot consume the whole budget on every scan.
	if selected == nil {
		groups := map[string][]string{}
		var domains []string
		for _, key := range queue {
			domain := byImage[key].ref.Context().RegistryStr()
			if groups[domain] == nil {
				domains = append(domains, domain)
			}
			groups[domain] = append(groups[domain], key)
		}
		m.versionDomains = domainsByHost
		previous := m.versionAfter
		m.versionAfter = make(map[string]string, len(domains))
		for _, known := range domainsByHost {
			for domain := range known {
				m.versionAfter[domain] = previous[domain]
			}
		}
		queue = queue[:0]
		for _, domain := range rotateAfter(domains, m.lastRegistry) {
			queue = append(queue, rotateAfter(groups[domain], m.versionAfter[domain])...)
		}
	}
	lookups := 0
	for _, key := range queue {
		item := byImage[key]
		domain := item.ref.Context().RegistryStr()
		for _, t := range item.targets {
			if lookups >= 32 || m.workAllowed(ctx) != nil {
				return
			}
			if throttled[domain] != nil || !m.hostAllowed(t.host, t.node) {
				continue
			}
			allowed := func() bool { return m.workAllowed(ctx) == nil && m.hostAllowed(t.host, t.node) }
			lookups++
			if selected == nil {
				m.lastRegistry, m.versionAfter[domain] = domain, key
			}
			checkCtx, stop := context.WithTimeout(ctx, 15*time.Second)
			tag, err := m.newerTag(checkCtx, item.ref, *t.result, allowed)
			stop()
			var status RegistryHTTPError
			if errors.As(err, &status) && status.Status == 429 {
				throttled[domain] = err
			}
			// Interrupted lookups consume budget but another owner may still succeed.
			if !allowed() {
				continue
			}
			if err == nil {
				for _, replica := range item.targets {
					if m.hostAllowed(replica.host, replica.node) {
						replica.result.NewerTag, replica.result.VersionNote = tag, ""
					}
				}
			}
			break
		}
	}
}
