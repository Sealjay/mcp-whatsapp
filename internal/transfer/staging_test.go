package transfer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareUploadStagingClearsOnlyItsInterruptedUploads(t *testing.T) {
	mediaRoot := t.TempDir()
	storeA, storeB := t.TempDir(), t.TempDir()
	leftover := func(dir string) string {
		t.Helper()
		stage, err := os.MkdirTemp(dir, uploadStagePrefix)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(stage, "attachment.pdf")
		if err := os.WriteFile(path, []byte("private fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stageA, err := PrepareUploadStaging(mediaRoot, storeA)
	if err != nil {
		t.Fatal(err)
	}
	stageB, err := PrepareUploadStaging(mediaRoot, storeB)
	if err != nil {
		t.Fatal(err)
	}
	oldA, oldB, manual := leftover(stageA), leftover(stageB), leftover(mediaRoot)
	restarted, err := PrepareUploadStaging(mediaRoot, storeA)
	if err != nil || restarted != stageA {
		t.Fatalf("restart staging: %q, %v", restarted, err)
	}
	if _, err := os.Stat(oldA); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted upload survived: %v", err)
	}
	for _, path := range []string{oldB, manual} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("unrelated file changed: %v", err)
		}
	}
}
