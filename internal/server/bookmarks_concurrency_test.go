package server

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBookmarksSerializeWritesAcrossBrowserApps(t *testing.T) {
	isolateTestStorage(t)
	path := filepath.Join(t.TempDir(), "shared.xlsx")
	writeMultiSheetWorkbook(t, path)
	a, b := prepareFeatureApp(t, path), prepareFeatureApp(t, path)
	defer a.Close()
	defer b.Close()
	call := func(app *App, body io.Reader) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/bookmarks", body)
		req = localTestConnection(req)
		req.Header.Set("X-ExcelLens-Token", app.token)
		out := httptest.NewRecorder()
		app.Handler().ServeHTTP(out, req)
		return out
	}
	// Hold the shared per-file persistence lock to confirm another browser tab
	// serializes its read-modify-write behind the lock instead of bypassing it.
	_, unlock, err := lockWorkbookSetting(t.Context(), "annotations", a.currentWorkbook().Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	two := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		two <- call(b, strings.NewReader(`{"action":"save","sheet":"First","ref":"B1","note":"second tab"}`))
	}()
	select {
	case <-two:
		unlock()
		t.Fatal("second tab bypassed the lock and can overwrite the first snapshot")
	case <-time.After(40 * time.Millisecond):
	}
	unlock()
	one := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		one <- call(a, strings.NewReader(`{"action":"save","sheet":"First","ref":"A1","note":"first tab"}`))
	}()
	for _, ch := range []chan *httptest.ResponseRecorder{one, two} {
		select {
		case out := <-ch:
			if out.Code != 200 {
				t.Fatal(out.Code, out.Body.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("bookmark transaction did not finish")
		}
	}
	var store bookmarkStore
	if err := json.Unmarshal(featureCall(t, a, "GET", "/api/bookmarks", "").Body.Bytes(), &store); err != nil || len(store.Items) != 2 {
		t.Fatal("a tab's mark was lost", store, err)
	}
}
