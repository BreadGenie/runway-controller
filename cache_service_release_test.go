package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseReplacePreservesPrevious(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	for _, value := range []string{"first", "second", "second"} {
		if err := releaseReplace(path, []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	previous, err := os.ReadFile(path + ".previous")
	if err != nil || string(previous) != "first" {
		t.Fatalf("previous = %q, %v", previous, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("private config: %v %v", info, err)
	}
}

func TestReleaseTLSIdentity(t *testing.T) {
	dir := t.TempDir()
	local := func(path string) string { return filepath.Join(dir, path) }
	c := cacheServiceConfig{CertificateFile: "certificate.pem", PrivateKeyFile: "private-key.pem", CacheDataCAFile: "ca.pem"}
	if err := prepareCacheServiceTLS(c, local, "runway-cache-svc.example.test"); err != nil {
		t.Fatal(err)
	}
	certificate, _ := os.ReadFile(local(c.CertificateFile))
	ca, _ := os.ReadFile(local(c.CacheDataCAFile))
	if string(certificate) != string(ca) {
		t.Fatal("public CA differs from service certificate")
	}
	if err := os.WriteFile(local(c.CacheDataCAFile), []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(local(c.PrivateKeyFile))
	if err := prepareCacheServiceTLS(c, local, "runway-cache-svc.example.test"); err != nil {
		t.Fatal(err)
	}
	ca, _ = os.ReadFile(local(c.CacheDataCAFile))
	if string(certificate) != string(ca) {
		t.Fatal("public CA not repaired on initialization")
	}
	after, _ := os.ReadFile(local(c.PrivateKeyFile))
	if string(before) != string(after) {
		t.Fatal("TLS key replaced")
	}
	if err := prepareCacheServiceTLS(c, local, "different.example.test"); err == nil {
		t.Fatal("accepted incompatible identity")
	}
	if err := os.Remove(local(c.CertificateFile)); err != nil {
		t.Fatal(err)
	}
	if err := prepareCacheServiceTLS(c, local, "runway-cache-svc.example.test"); err == nil {
		t.Fatal("accepted partial identity")
	}
}

// The released units are the only containment between the mesh ingress and
// the data side's journal and keys, so their hardening is pinned here.
func TestRegionalCacheUnitsAreSandboxed(t *testing.T) {
	units := map[string][]string{
		"runway-cache-service.service": {
			"ReadOnlyPaths=/etc/runway",
			"InaccessiblePaths=-/var/lib/runway-cache ",
			" -/etc/runway/cache-data.json ",
		},
		"runway-cache-data.service": {
			"ExecStartPre=+/usr/local/bin/runway-controller --action cache-service-init ",
			"ReadWritePaths=/var/lib/runway-cache\n",
			"InaccessiblePaths=-/etc/runway/signing-key.pem ",
		},
		"runway-cache-reconcile.service": {"StateDirectory=runway/cache-reconcile\n"},
	}
	common := []string{
		"CapabilityBoundingSet=\n", "NoNewPrivileges=yes\n", "ProtectSystem=strict\n",
		"ProtectHome=yes\n", "PrivateTmp=yes\n", "PrivateDevices=yes\n",
		"RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX\n", "UMask=0077\n",
	}
	for name, want := range units {
		raw, err := os.ReadFile(filepath.Join("deploy", "regional-cache", "systemd", name))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range append(common, want...) {
			if !strings.Contains(string(raw), line) {
				t.Errorf("%s lacks %q", name, line)
			}
		}
		if strings.Contains(string(raw), "\nUser=") {
			t.Errorf("%s: protected-file checks require root ownership of the reader", name)
		}
	}
}

func TestReleaseReplaceNeverWritesThroughLinks(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0600); err != nil {
		t.Fatal(err)
	}
	untouched := func() {
		t.Helper()
		if raw, err := os.ReadFile(victim); err != nil || string(raw) != "untouched" {
			t.Fatalf("wrote through a link: %q %v", raw, err)
		}
	}

	// A symlink in place of the config is refused, not followed or replaced.
	config := filepath.Join(dir, "config")
	if err := os.Symlink(victim, config); err != nil {
		t.Fatal(err)
	}
	if err := releaseReplace(config, []byte("new")); err == nil {
		t.Fatal("accepted a symlinked config")
	}
	untouched()

	// A planted .previous symlink is replaced, not written through.
	config = filepath.Join(dir, "config2")
	if err := os.WriteFile(config, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, config+".previous"); err != nil {
		t.Fatal(err)
	}
	if err := releaseReplace(config, []byte("new")); err != nil {
		t.Fatal(err)
	}
	untouched()
	if info, err := os.Lstat(config + ".previous"); err != nil || !info.Mode().IsRegular() {
		t.Fatalf(".previous is not a fresh file: %v %v", info, err)
	}

	// A hard-linked or group-writable config is refused.
	hard := filepath.Join(dir, "config3")
	if err := os.Link(victim, hard); err != nil {
		t.Fatal(err)
	}
	if err := releaseReplace(hard, []byte("new")); err == nil {
		t.Fatal("accepted a multiply linked config")
	}
	untouched()
	loose := filepath.Join(dir, "config4")
	if err := os.WriteFile(loose, []byte("old"), 0620); err != nil || os.Chmod(loose, 0620) != nil {
		t.Fatal(err)
	}
	if err := releaseReplace(loose, []byte("new")); err == nil {
		t.Fatal("accepted a group-writable config")
	}
}
