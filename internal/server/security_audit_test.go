package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSafeImageDownloadNameSanitizesHeaderInjection(t *testing.T) {
	name, ext := safeImageDownloadName("evil\"\r\nX-Injected: 1.png", 7)
	if strings.ContainsAny(name, "\r\n\"\\/") || strings.ContainsAny(ext, "\r\n\"\\/") {
		t.Fatalf("unsafe download name/ext: name=%q ext=%q", name, ext)
	}
	if ext != ".png" {
		t.Fatalf("unexpected ascii ext: %q", ext)
	}
	name2, ext2 := safeImageDownloadName("name.evil\r\n", 2)
	if ext2 != "" || strings.ContainsAny(name2, "\r\n") {
		t.Fatalf("unexpected fallback for invalid extension: name=%q ext=%q", name2, ext2)
	}
}

func TestUnauthenticatedTicketRoutesCannotAllocateSessions(t *testing.T) {
	isolateTestStorage(t)
	root, err := New()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	handler := root.Handler()
	routes := []string{
		"/api/image/content?sheet=S1&id=0&ticket=bad",
		"/api/export/download?id=job1&ticket=bad",
		"/api/search/export?id=job1&ticket=bad",
		"/api/edits/download?id=art1&ticket=bad",
	}
	for i := 0; i < 40; i++ {
		for _, route := range routes {
			req := httptest.NewRequest(http.MethodGet, route, nil)
			req = localTestConnection(req)
			req.Header.Set("X-ExcelLens-Session", randomID())
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				t.Fatalf("unauthenticated ticket route %s unexpectedly succeeded", route)
			}
		}
	}
	root.sessionsMu.Lock()
	count := len(root.sessions)
	root.sessionsMu.Unlock()
	if count != 0 {
		t.Fatalf("unauthenticated ticket requests allocated %d sessions", count)
	}
}
