package app

import (
	"os"

	"sync"
)

// Only stdin/stdout are protocol traffic; all diagnostics remain on stderr.
type WorkspaceGuardStdio struct {
	Input  *os.File
	Output *os.File
	once   sync.Once
}

func (s *WorkspaceGuardStdio) Read(p []byte) (int, error)  { return s.Input.Read(p) }
func (s *WorkspaceGuardStdio) Write(p []byte) (int, error) { return s.Output.Write(p) }
func (s *WorkspaceGuardStdio) Close() error {
	var err error
	s.once.Do(func() { err = s.Input.Close() })
	return err
}
