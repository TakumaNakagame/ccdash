package selfupdate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStandInGetsNoToken: CCDASH_RELEASES_API redirects the release
// lookups, and the GitHub token never goes anywhere but api.github.com.
func TestStandInGetsNoToken(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9","assets":[]}`))
	}))
	defer srv.Close()
	t.Setenv("CCDASH_RELEASES_API", srv.URL+"/repos/x/y")
	t.Setenv("CCDASH_GITHUB_TOKEN", "secret-token")
	resetToken()
	defer resetToken()
	_, err := LatestTag(context.Background(), ChannelStable)
	if err == nil || !strings.Contains(err.Error(), "no release asset") {
		t.Fatalf("LatestTag through the stand-in: %v", err)
	}
	if len(auth) != 1 || auth[0] != "" {
		t.Fatalf("Authorization sent to the stand-in: %q", auth)
	}
}
