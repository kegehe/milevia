package app

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGitHubCLIManagedConnectionRequiresLocalDesktopSession(t *testing.T) {
	s := &Server{config: Config{Mode: "desktop-api", SessionToken: "desktop-session", DataDir: t.TempDir()}}
	for _, tc := range []struct {
		name, addr, token string
		allowed           bool
	}{
		{"desktop", "127.0.0.1:12345", "desktop-session", s.managedGitHubCLIEnabled()},
		{"remote", "192.0.2.10:12345", "desktop-session", false},
		{"missing token", "127.0.0.1:12345", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/github/login?install=1", nil)
			r.RemoteAddr = tc.addr
			r.Header.Set("X-Milevia-Session", tc.token)
			if got := s.canInstallGitHubCLI(r); got != tc.allowed {
				t.Fatalf("install admission = %v, want %v", got, tc.allowed)
			}
			if !tc.allowed {
				w := httptest.NewRecorder()
				s.githubStartLogin(w, r)
				if w.Code != http.StatusForbidden || s.githubLogin != nil {
					t.Fatalf("unauthorized install: HTTP %d, %+v", w.Code, s.githubLogin)
				}
			}
		})
	}
	s.config.Mode = "web"
	r := httptest.NewRequest(http.MethodPost, "/api/github/login?install=1", nil)
	r.RemoteAddr = "127.0.0.1:12345"
	r.Header.Set("X-Milevia-Session", "desktop-session")
	if s.canInstallGitHubCLI(r) {
		t.Fatal("web mode accepted a desktop install")
	}
}

func TestGitHubCLIConcurrentRequestReusesPreparingAttempt(t *testing.T) {
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
		t.Skip("managed GitHub CLI targets the Windows x64 desktop build")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Server{
		config: Config{Mode: "desktop-api", SessionToken: "desktop-session", DataDir: t.TempDir()},
		githubLogin: &githubLoginAttempt{
			state:  githubLoginState{Status: "preparing", AttemptID: "shared", Phase: "downloading"},
			cancel: cancel,
		},
	}
	request := func(method, query string) githubLoginState {
		t.Helper()
		r := httptest.NewRequest(method, "/api/github/login?"+query, nil)
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("X-Milevia-Session", "desktop-session")
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, r)
		var state githubLoginState
		if err := json.NewDecoder(w.Body).Decode(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	if got := request(http.MethodPost, "install=1"); got.AttemptID != "shared" || got.Status != "preparing" || !got.CanInstall {
		t.Fatalf("concurrent request did not reuse installation: %+v", got)
	}
	if got := request(http.MethodDelete, "attemptId=shared"); got.Status != "cancelling" || ctx.Err() != context.Canceled {
		t.Fatalf("cancel did not stop installation: %+v, %v", got, ctx.Err())
	}
}

func TestGitHubCLIDownloadRejectsCorruptedMirrorAndUsesVerifiedFallback(t *testing.T) {
	const binary = "genuine"
	digest := sha256.Sum256([]byte(binary))
	release := githubCLIArchive{Size: int64(len(binary)), SHA256: hex.EncodeToString(digest[:])}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mirror":
			_, _ = w.Write([]byte("corrupt"))
		case "/official":
			_, _ = w.Write([]byte(binary))
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()
	path := filepath.Join(t.TempDir(), "download.zip")
	var phases []string
	progress := func(phase string, downloaded, _ int64) {
		if downloaded == 0 {
			phases = append(phases, phase)
		}
	}
	if err := downloadGitHubCLI(context.Background(), origin.Client(), []string{origin.URL + "/mirror", origin.URL + "/offline"}, path, release, progress); !errors.Is(err, errGitHubCLIIntegrity) {
		t.Fatalf("expected a checksum error, got %v", err)
	}
	phases = nil
	if err := downloadGitHubCLI(context.Background(), origin.Client(), []string{origin.URL + "/mirror", origin.URL + "/official"}, path, release, progress); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(path)
	if err != nil || string(content) != binary {
		t.Fatalf("published bytes are not the verified fallback: %q, %v", content, err)
	}
	if strings.Join(phases, ",") != "downloading,verifying,downloading,verifying" {
		t.Fatalf("unexpected phases: %v", phases)
	}
}

func TestGitHubCLIExtractsOnlyExpectedFiles(t *testing.T) {
	for _, executable := range []string{"bin/gh.exe", "../gh.exe", "LICENSE"} {
		t.Run(executable, func(t *testing.T) {
			archivePath := filepath.Join(t.TempDir(), "gh.zip")
			file, err := os.Create(archivePath)
			if err != nil {
				t.Fatal(err)
			}
			writer := zip.NewWriter(file)
			for _, name := range []string{"LICENSE", executable} {
				entry, err := writer.Create(name)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := entry.Write([]byte("fixture")); err != nil {
					t.Fatal(err)
				}
			}
			if err := errors.Join(writer.Close(), file.Close()); err != nil {
				t.Fatal(err)
			}
			dest := t.TempDir()
			err = extractGitHubCLI(archivePath, dest)
			if executable == "bin/gh.exe" {
				if err != nil || !githubCLIFileExists(filepath.Join(dest, "gh.exe")) {
					t.Fatalf("expected executable in staging directory: %v", err)
				}
			} else if err == nil || githubCLIFileExists(filepath.Join(dest, "gh.exe")) {
				t.Fatalf("unexpected executable was accepted: %v", err)
			}
		})
	}
}

func TestGitHubCLIPublishesOverPartialInstallation(t *testing.T) {
	for _, existingExecutable := range []bool{false, true} {
		name := "missing executable"
		if existingExecutable {
			name = "damaged executable"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			staged, target := filepath.Join(root, "staged"), filepath.Join(root, "installed")
			write := func(dir, file, content string) {
				t.Helper()
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write(staged, "gh.exe", "verified executable")
			write(staged, "LICENSE", "verified license")
			write(target, "LICENSE", "leftover license")
			if existingExecutable {
				write(target, "gh.exe", "damaged executable")
			}
			if err := publishGitHubCLIFiles(staged, target); err != nil {
				t.Fatal(err)
			}
			for file, want := range map[string]string{"gh.exe": "verified executable", "LICENSE": "verified license"} {
				got, err := os.ReadFile(filepath.Join(target, file))
				if err != nil || string(got) != want {
					t.Fatalf("%s = %q, expected %q (%v)", file, got, want, err)
				}
			}
		})
	}
}

func TestGitHubCLIRepairOnlyIdentifiesDamagedManagedExecutable(t *testing.T) {
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
		t.Skip("managed GitHub CLI targets the Windows x64 desktop build")
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("ProgramFiles", t.TempDir())
	s := &Server{config: Config{Mode: "desktop-api", DataDir: t.TempDir()}}
	path := s.managedGitHubCLIPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not a Windows executable"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.githubCLI(context.Background(), nil, 4096, "--version")
	if !hasGitHubErrorCode(err, "github_cli_missing") {
		cmd := s.githubCommand(context.Background(), "--version")
		t.Fatalf("damaged managed CLI should trigger repair: %v (start %q: %v)", err, cmd.Path, cmd.Run())
	}

	systemDir := t.TempDir()
	systemPath := filepath.Join(systemDir, "gh.exe")
	if err := os.WriteFile(systemPath, []byte("not a Windows executable"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", systemDir)
	if got := s.githubCommand(context.Background(), "--version").Path; !strings.EqualFold(got, systemPath) {
		t.Fatalf("expected system CLI %q, got %q", systemPath, got)
	}
	_, _, err = s.githubCLI(context.Background(), nil, 4096, "--version")
	if !hasGitHubErrorCode(err, "github_unavailable") {
		t.Fatalf("damaged system CLI should report a start failure: %v", err)
	}
}
