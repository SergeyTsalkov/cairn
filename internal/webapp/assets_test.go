package webapp

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestAssetVersions(t *testing.T) {
	h := setup(t)
	_, body := h.get("/login", "")
	links := regexp.MustCompile(`(?:href|src|data-new|data-alert)="(/static/[^"]+)"`).FindAllStringSubmatch(body, -1)
	if len(links) < 5 {
		t.Fatalf("want versioned links for app.css, app.js and the favicons, got %v", links)
	}
	for _, l := range links {
		u := l[1]
		if !regexp.MustCompile(`^/static/[\w.-]+\?v=[0-9a-f]{10}$`).MatchString(u) {
			t.Errorf("unversioned link %s", u)
			continue
		}
		resp, _ := h.get(u, "")
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Errorf("%s: %d, Cache-Control %q", u, resp.StatusCode, resp.Header.Get("Cache-Control"))
		}
		// Without the hash, or with an old one, the short cache stays.
		path := strings.SplitN(u, "?", 2)[0]
		for _, other := range []string{path, path + "?v=0000000000"} {
			if resp, _ := h.get(other, ""); resp.StatusCode != http.StatusOK || strings.Contains(resp.Header.Get("Cache-Control"), "immutable") {
				t.Errorf("%s: %d, Cache-Control %q", other, resp.StatusCode, resp.Header.Get("Cache-Control"))
			}
		}
	}
	if _, err := assetURL("nope.css"); err == nil {
		t.Error("unknown asset accepted")
	}
	if h, _ := assetURL("app.css"); h == "" || assetHashes["app.css"] == assetHashes["app.js"] {
		t.Errorf("hashes: %v", assetHashes)
	}
}
