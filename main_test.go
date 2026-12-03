package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPartialRunwayAppCredentialsDoNotFallbackToGH(t *testing.T) {
	variables := []string{"RUNWAY_GITHUB_APP_CLIENT_ID", "RUNWAY_GITHUB_APP_INSTALLATION_ID", "RUNWAY_GITHUB_APP_PRIVATE_KEY_FILE"}
	for _, supplied := range variables {
		t.Run(supplied, func(t *testing.T) {
			for _, variable := range variables {
				t.Setenv(variable, "")
			}
			t.Setenv("RUNWAY_GITHUB_TOKEN_FILE", "")
			t.Setenv(supplied, "123")
			// No gh executable is available: partial App config must fail as
			// such, rather than unexpectedly using an operator's login.
			t.Setenv("PATH", "")
			client, err := authenticatedClient(context.Background(), "https://github.com/test/repo")
			if client != nil || err == nil || !strings.Contains(err.Error(), "provide all three RUNWAY_GITHUB_APP_*") {
				t.Fatalf("unexpected partial App configuration result: %v", err)
			}
		})
	}
}

func TestTokenFileCredentialIsExclusiveAndNeverFallsBackToGH(t *testing.T) {
	for _, variable := range []string{"RUNWAY_GITHUB_APP_CLIENT_ID", "RUNWAY_GITHUB_APP_INSTALLATION_ID", "RUNWAY_GITHUB_APP_PRIVATE_KEY_FILE"} {
		t.Setenv(variable, "")
	}
	t.Setenv("PATH", "")
	// A test cannot create the root-owned file; an unreadable one must fail as such.
	t.Setenv("RUNWAY_GITHUB_TOKEN_FILE", t.TempDir()+"/missing")
	client, err := authenticatedClient(context.Background(), "https://github.com/test/repo")
	if client != nil || err == nil || !strings.Contains(err.Error(), "protected GitHub credential unavailable") {
		t.Fatalf("token file was not the selected source: %v", err)
	}
	t.Setenv("RUNWAY_GITHUB_APP_CLIENT_ID", "123")
	client, err = authenticatedClient(context.Background(), "https://github.com/test/repo")
	if client != nil || err == nil || !strings.Contains(err.Error(), "select one GitHub credential source") {
		t.Fatalf("token file combined with App configuration: %v", err)
	}
}

// The CLI must not create a scale set name that Central would then refuse on a pool, since
// that would only be discovered at pool save. These are the same values the pool's own
// validation refuses.
func TestScaleSetNameMatchesWhatAPoolAccepts(t *testing.T) {
	accepted := []string{"runway-dogfood", "runway-frappe", "runway-4vcpu-8gb", "runway-a"}
	for _, name := range accepted {
		if !scaleSetName.MatchString(name) {
			t.Errorf("pool would accept %q, but the CLI refuses it", name)
		}
	}
	refused := []string{"dogfood", "Runway-4vcpu-8gb", "runway_4vcpu_8gb", "runway-4VCPU-8GB", "runway", "", "runway-"}
	for _, name := range refused {
		if scaleSetName.MatchString(name) {
			t.Errorf("the CLI would create %q, but a pool refuses it", name)
		}
	}
}

func TestGitHubAppKeyNeedsPrivateCustody(t *testing.T) {
	t.Setenv("RUNWAY_GITHUB_TOKEN_FILE", "")
	t.Setenv("RUNWAY_GITHUB_APP_CLIENT_ID", "Iv1.test")
	t.Setenv("RUNWAY_GITHUB_APP_INSTALLATION_ID", "123")
	t.Setenv("PATH", "")
	dir := t.TempDir()
	key := filepath.Join(dir, "app.pem")
	if err := os.WriteFile(key, []byte("not a key"), 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.pem")
	if err := os.Symlink(key, link); err != nil {
		t.Fatal(err)
	}
	hard := filepath.Join(dir, "hard.pem")
	refused := func(name string) {
		t.Helper()
		client, err := authenticatedClient(context.Background(), "https://github.com/test/repo")
		if client != nil || err == nil || !strings.Contains(err.Error(), "private regular file") {
			t.Fatalf("%s App key accepted: %v", name, err)
		}
	}
	t.Setenv("RUNWAY_GITHUB_APP_PRIVATE_KEY_FILE", key)
	refused("world-readable")
	if err := os.Chmod(key, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNWAY_GITHUB_APP_PRIVATE_KEY_FILE", link)
	refused("symlinked")
	if err := os.Link(key, hard); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNWAY_GITHUB_APP_PRIVATE_KEY_FILE", key)
	refused("multiply linked")
	if err := os.Remove(hard); err != nil {
		t.Fatal(err)
	}
	// A private single-link file passes custody and fails only as a key.
	client, err := authenticatedClient(context.Background(), "https://github.com/test/repo")
	if client != nil || err == nil || strings.Contains(err.Error(), "private regular file") {
		t.Fatalf("private App key refused on custody: %v", err)
	}
}
