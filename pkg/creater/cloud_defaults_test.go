package creater

import (
	"strings"
	"testing"
)

func TestCloudNeedsExplicitAddress(t *testing.T) {
	t.Setenv("STORAGE_LOCK_CLOUD_URL", "")
	t.Setenv("STORAGE_LOCK_CONFIG_DIR", t.TempDir())
	_, err := CreateStorage("cloud", "")
	if err == nil {
		t.Fatal("expected error when no address configured")
	}
	if !strings.Contains(err.Error(), "cloud storage needs a server URL") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestFirebaseNeedsExplicitDSN(t *testing.T) {
	_, err := CreateStorage("firebase", "")
	if err == nil {
		t.Fatal("expected error when firebase dsn empty")
	}
	if !strings.Contains(err.Error(), "firebase storage needs a database URL") {
		t.Fatalf("unexpected error: %v", err)
	}
}
