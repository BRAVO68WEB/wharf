package dashboard

import "testing"

func TestCollapseRepoPath_analyticsDoesNotStealTag(t *testing.T) {
	got, ok := collapseRepoPath("/library/nginx/analytics")
	if !ok || got != "/library%2Fnginx/analytics" {
		t.Fatalf("analytics path = %q ok=%v", got, ok)
	}
	got, ok = collapseRepoPath("/library/nginx/tags/analytics")
	if !ok || got != "/library%2Fnginx/tags/analytics" {
		t.Fatalf("tag path = %q ok=%v", got, ok)
	}
	got, ok = collapseRepoPath("/library/nginx/manifests/sha256:" + repeatHex())
	if !ok || got != "/library%2Fnginx/manifests/sha256:"+repeatHex() {
		t.Fatalf("manifest path = %q ok=%v", got, ok)
	}
}

func repeatHex() string {
	return "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
}
