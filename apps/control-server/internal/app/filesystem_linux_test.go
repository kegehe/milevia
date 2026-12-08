package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLocalFilesystemTextWriteRejectsNamedPipe(t *testing.T) {
	root := t.TempDir()
	const name = "notes.txt"
	if err := unix.Mkfifo(filepath.Join(root, name), 0o600); err != nil {
		t.Fatal(err)
	}
	fs := &LocalFilesystem{projectPath: root}
	finished := make(chan error, 1)
	go func() {
		finished <- fs.WriteFile(context.Background(), name, []byte("replacement"), fileWriteOptions{textEdit: true})
	}()
	select {
	case err := <-finished:
		if !errors.Is(err, errFileNotRegular) {
			t.Fatalf("named pipe write: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("text write blocked while checking the named pipe")
	}
}
