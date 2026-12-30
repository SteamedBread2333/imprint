package mcp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/SteamedBread2333/imprint/pkg/imprint"
)

func TestResolveVaultDirFromProject(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(imprint.ConfigPath(root), []byte("host:\n  listen: 127.0.0.1:9470\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldGetwd := Getwd
	oldEnv := Env
	Getwd = func() (string, error) { return "/tmp/wrong-cwd", nil }
	Env = func(k string) string { return "" }
	t.Cleanup(func() { Getwd = oldGetwd; Env = oldEnv })

	got, err := resolveVaultDir(Config{Project: root}, &configLoader{})
	if err != nil {
		t.Fatal(err)
	}
	want, err := imprint.ProjectVaultDir(root, os.UserHomeDir)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestResolveVaultDirFromProjectRelativeVault(t *testing.T) {
	root := t.TempDir()
	vaultRel := ".imprint"
	vaultAbs := filepath.Join(root, vaultRel)
	if err := os.MkdirAll(vaultAbs, 0o755); err != nil {
		t.Fatal(err)
	}
	oldGetwd := Getwd
	Getwd = func() (string, error) { return "/tmp/wrong-cwd", nil }
	t.Cleanup(func() { Getwd = oldGetwd })

	got, err := resolveVaultDir(Config{Project: root, Vault: vaultRel}, &configLoader{})
	if err != nil {
		t.Fatal(err)
	}
	if got != vaultAbs {
		t.Fatalf("got %q want %q", got, vaultAbs)
	}
}

func TestResolvePluginConfigFromProjectIgnoresCwd(t *testing.T) {
	rootA := t.TempDir()
	rootB := t.TempDir()
	for _, root := range []string{rootA, rootB} {
		cfgPath := imprint.ConfigPath(root)
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, []byte("vault: .imprint\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldGetwd := Getwd
	Getwd = func() (string, error) { return rootB, nil }
	t.Cleanup(func() { Getwd = oldGetwd })

	got := resolvePluginConfigPathForRun(Config{Project: rootA}, imprint.DefaultVaultDir(rootA))
	want := imprint.ConfigPath(rootA)
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestResolveVaultDirFromIMPRINTProjectEnv(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(imprint.ConfigPath(root), []byte("host:\n  listen: 127.0.0.1:9470\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldEnv := Env
	Env = func(k string) string {
		if k == "IMPRINT_PROJECT" {
			return root
		}
		return ""
	}
	t.Cleanup(func() { Env = oldEnv })

	got, err := resolveVaultDir(Config{}, &configLoader{})
	if err != nil {
		t.Fatal(err)
	}
	want, err := imprint.ProjectVaultDir(root, os.UserHomeDir)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestConfigLoaderSharesOneLoadPerPath(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	write := func(root, body string) string {
		t.Helper()
		path := imprint.ConfigPath(root)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	path := write(root, "vault: .imprint\nshelves:\n  enabled: true\n")
	configs := &configLoader{}
	if _, err := resolveVaultDir(Config{Project: root}, configs); err != nil {
		t.Fatal(err)
	}
	first := configs.cfg
	if first == nil {
		t.Fatal("resolveVaultDir did not go through the loader")
	}
	// Broken yaml on disk proves later steps do not read the file again.
	write(root, "vault: [\n")
	again, err := configs.load(path)
	if err != nil || again != first {
		t.Fatalf("same path reloaded: cfg=%p first=%p err=%v", again, first, err)
	}
	if svc := loadShelvesForMCP(path, configs); svc == nil || !svc.Status().Enabled {
		t.Fatal("shelves did not use the shared config")
	}

	moved, err := configs.load(write(other, "vault: .imprint\n"))
	if err != nil || moved == first {
		t.Fatalf("another path reused the old config: err=%v", err)
	}
	if _, err := configs.load(path); err == nil {
		t.Fatal("broken yaml did not surface an error")
	}
	if got, err := configs.load(imprint.ConfigPath(other)); err != nil || got != moved {
		t.Fatalf("a failed load dropped the good config: err=%v", err)
	}
}
