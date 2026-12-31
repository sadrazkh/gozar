package main

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestServiceEnv(t *testing.T) {
	got := serviceEnv("# ports\n GOZAR_PANEL=:9443 \r\nGOZAR_DATA=\"/srv/gozar\"\n#GOZAR_DNS=off\nPATH=/evil\nGOZAR_HTTP=':80'")
	want := map[string]string{"GOZAR_PANEL": ":9443", "GOZAR_DATA": "/srv/gozar", "GOZAR_HTTP": ":80"}
	if !maps.Equal(got, want) {
		t.Errorf("got %v", got)
	}
}

func TestAsServiceUsesTheInstalledServer(t *testing.T) {
	dir := t.TempDir() // ours, so there is no user to switch to
	file := filepath.Join(dir, "gozar.env")
	if err := os.WriteFile(file, []byte("GOZAR_PANEL=:9443\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOZAR_DATA", "")
	t.Setenv("GOZAR_PANEL", "")
	if err := asService(filepath.Join(dir, "none"), file); err != nil || loadConfig().data != "data" {
		t.Errorf("without a service: %v, %+v", err, loadConfig())
	}
	if err := asService(dir, file); err != nil {
		t.Fatal(err)
	}
	if c := loadConfig(); c.data != dir || c.panel != ":9443" {
		t.Errorf("got %+v", c)
	}
	t.Setenv("GOZAR_DATA", "elsewhere")
	if err := asService(dir, file); err != nil || loadConfig().data != "elsewhere" {
		t.Errorf("a data directory given by hand was ignored: %v", err)
	}
}
