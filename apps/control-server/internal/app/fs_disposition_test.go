package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestContentDispositionFilename(t *testing.T) {
	cases := []struct {
		name string
		path string
		want string
	}{
		{
			name: "ascii",
			path: "docs/report.pdf",
			want: "attachment; filename=report.pdf",
		},
		{
			name: "chinese",
			path: "docs/需求说明.pdf",
			want: "attachment; filename=____.pdf; filename*=UTF-8''%E9%9C%80%E6%B1%82%E8%AF%B4%E6%98%8E.pdf",
		},
		{
			name: "chinese with spaces and ascii",
			path: "报告 v2 final.docx",
			want: "attachment; filename=___v2_final.docx; filename*=UTF-8''%E6%8A%A5%E5%91%8A%20v2%20final.docx",
		},
		{
			name: "chinese with reserved characters",
			path: "a;b'c 中.pdf",
			want: "attachment; filename=a_b_c__.pdf; filename*=UTF-8''a%3Bb%27c%20%E4%B8%AD.pdf",
		},
		{
			name: "invalid utf8 name keeps ascii fallback only",
			path: "bad\xffname.txt",
			want: "attachment; filename=bad_name.txt",
		},
		{
			name: "header injection stays in ascii fallback",
			path: "evil\r\nX-Test: 1.txt",
			want: "attachment; filename=evil__X-Test__1.txt",
		},
		{
			name: "dots only",
			path: ".",
			want: "attachment; filename=download",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := contentDispositionFilename(testCase.path); got != testCase.want {
				t.Fatalf("contentDispositionFilename(%q) = %q, want %q", testCase.path, got, testCase.want)
			}
		})
	}
}

func TestFSDownloadContentDispositionKeepsChineseName(t *testing.T) {
	server := newTestServer(t)
	root := t.TempDir()
	const filename = "需求说明.pdf"
	if err := os.WriteFile(filepath.Join(root, filename), []byte("pdf"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	addFilesystemTestProject(t, server, root)

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/projects/files/fs/download?path="+filename, nil)
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, response = %s", response.Code, response.Body.String())
	}
	disposition := response.Header().Get("Content-Disposition")
	if !strings.Contains(disposition, "filename*=UTF-8''%E9%9C%80%E6%B1%82%E8%AF%B4%E6%98%8E.pdf") {
		t.Fatalf("missing RFC 5987 filename in %q", disposition)
	}
	if !strings.Contains(disposition, "filename=____.pdf") {
		t.Fatalf("missing ascii fallback filename in %q", disposition)
	}
}

func TestFSRawSVGContentDispositionKeepsChineseName(t *testing.T) {
	server := newTestServer(t)
	root := t.TempDir()
	const filename = "图标.svg"
	if err := os.WriteFile(filepath.Join(root, filename), []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	addFilesystemTestProject(t, server, root)

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/projects/files/fs/raw?path="+filename, nil)
	server.routes().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, response = %s", response.Code, response.Body.String())
	}
	disposition := response.Header().Get("Content-Disposition")
	if !strings.Contains(disposition, "filename*=UTF-8''%E5%9B%BE%E6%A0%87.svg") {
		t.Fatalf("missing RFC 5987 filename in %q", disposition)
	}
}
