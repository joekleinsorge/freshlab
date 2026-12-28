package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

// Registry reads an image's OCI labels from a public registry, without a
// login. The labels name the version and the Git commit an image was built
// from, which is how the page knows what a running image contains.
type Registry struct {
	base   string // https://ghcr.io
	client *http.Client
	info   *memo[ImageInfo]

	mu       sync.Mutex
	tokens   map[string]registryToken
	tagCache map[string]tagList
}

type tagList struct {
	tags    []string
	expires time.Time
}

type registryToken struct {
	value   string
	expires time.Time
}

type ImageInfo struct {
	Version   string // org.opencontainers.image.version
	Revision  string // org.opencontainers.image.revision
	Note      string // dev.kleinsorge.<app>.note: the release's one-line headline
	Changelog string // dev.kleinsorge.changelog: the release's section of the app's CHANGELOG.md
	// DiffStat is dev.kleinsorge.diffstat, "files,additions,deletions" for the
	// release against the one before it. A private repository cannot be read
	// by the portal, so its images carry the totals.
	DiffStat string
}

func NewRegistry(base string) *Registry {
	return &Registry{base: strings.TrimRight(base, "/"), client: &http.Client{Timeout: 10 * time.Second},
		info: newMemo[ImageInfo](time.Minute), tagCache: map[string]tagList{}, tokens: map[string]registryToken{}}
}

// Info returns the labels of the image at repo (such as
// "joekleinsorge/rollout-demo") with the given digest, once per digest.
func (r *Registry) Info(ctx context.Context, repo, digest string) (ImageInfo, error) {
	return r.info.get(repo+"@"+digest, func() (ImageInfo, error) { return r.fetchInfo(ctx, repo, digest) })
}

// Tags lists the tags of repo, cached for a minute so a newly published
// release appears without a restart.
func (r *Registry) Tags(ctx context.Context, repo string) ([]string, error) {
	r.mu.Lock()
	c, ok := r.tagCache[repo]
	r.mu.Unlock()
	if ok && time.Now().Before(c.expires) {
		return c.tags, nil
	}
	token, err := r.token(ctx, repo)
	if err != nil {
		return nil, err
	}
	var out struct {
		Tags []string `json:"tags"`
	}
	if err := r.getJSON(ctx, r.base+"/v2/"+repo+"/tags/list?n=1000", token, "", &out); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.tagCache[repo] = tagList{out.Tags, time.Now().Add(time.Minute)}
	r.mu.Unlock()
	return out.Tags, nil
}

func (r *Registry) token(ctx context.Context, repo string) (string, error) {
	r.mu.Lock()
	t, ok := r.tokens[repo]
	r.mu.Unlock()
	if ok && time.Now().Before(t.expires) {
		return t.value, nil
	}
	u := r.base + "/token?service=" + url.QueryEscape(hostOf(r.base)) + "&scope=" + url.QueryEscape("repository:"+repo+":pull")
	var out struct {
		Token     string `json:"token"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := r.getJSON(ctx, u, "", "", &out); err != nil {
		return "", err
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 60
	}
	r.mu.Lock()
	r.tokens[repo] = registryToken{out.Token, time.Now().Add(time.Duration(out.ExpiresIn/2) * time.Second)}
	r.mu.Unlock()
	return out.Token, nil
}

func hostOf(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	return u.Host
}

func (r *Registry) getJSON(ctx context.Context, u, token, accept string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", u, resp.Status)
	}
	return json.Unmarshal(body, out)
}

const manifestTypes = "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json"

type manifest struct {
	Config    struct{ Digest string } `json:"config"`
	Manifests []struct {
		Digest      string            `json:"digest"`
		Annotations map[string]string `json:"annotations"`
		Platform    struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
		} `json:"platform"`
	} `json:"manifests"`
}

func (r *Registry) fetchInfo(ctx context.Context, repo, digest string) (ImageInfo, error) {
	token, err := r.token(ctx, repo)
	if err != nil {
		return ImageInfo{}, err
	}
	var m manifest
	if err := r.getJSON(ctx, r.base+"/v2/"+repo+"/manifests/"+digest, token, manifestTypes, &m); err != nil {
		return ImageInfo{}, err
	}
	if len(m.Manifests) > 0 {
		child := ""
		for _, c := range m.Manifests {
			// Skip attestation manifests; they carry no labels.
			if c.Annotations["vnd.docker.reference.type"] == "" && c.Platform.OS != "unknown" {
				child = c.Digest
				break
			}
		}
		if child == "" {
			return ImageInfo{}, errors.New("image index has no runnable manifest")
		}
		m = manifest{}
		if err := r.getJSON(ctx, r.base+"/v2/"+repo+"/manifests/"+child, token, manifestTypes, &m); err != nil {
			return ImageInfo{}, err
		}
	}
	if m.Config.Digest == "" {
		return ImageInfo{}, errors.New("image manifest has no config")
	}
	var cfg struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"config"`
	}
	if err := r.getJSON(ctx, r.base+"/v2/"+repo+"/blobs/"+m.Config.Digest, token, "", &cfg); err != nil {
		return ImageInfo{}, err
	}
	labels := cfg.Config.Labels
	return ImageInfo{
		Version:   labels["org.opencontainers.image.version"],
		Revision:  labels["org.opencontainers.image.revision"],
		Note:      labels["dev.kleinsorge."+path.Base(repo)+".note"],
		Changelog: labels["dev.kleinsorge.changelog"],
		DiffStat:  labels["dev.kleinsorge.diffstat"],
	}, nil
}
