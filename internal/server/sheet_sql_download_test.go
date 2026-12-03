package server

import (
	"bufio"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"excellens/internal/workbook"
)

func TestSQLDownloadClaimAndExpiry(t *testing.T) {
	a, book := sqlTwoSheets(t)
	req := sheetSQLRequest{Book: book, Sheet: "First", SQL: "SELECT amount FROM sheet", Output: sqlXLSXDownload}
	got := decodeResponse[struct {
		DownloadURL string `json:"downloadUrl"`
	}](t, sqlHTTP(t, a, req))
	if !strings.HasPrefix(got.DownloadURL, sqlDownloadPath+"?ticket=") {
		t.Fatal("missing download URL")
	}
	get := func(app *App, method string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		app.handleSQLDownload(w, httptest.NewRequest(method, got.DownloadURL, nil))
		return w
	}
	if w := get(&App{}, http.MethodGet); w.Code != 404 {
		t.Fatal("other session", w.Code)
	}
	if w := get(a, http.MethodHead); w.Code != 405 {
		t.Fatal("HEAD", w.Code)
	}
	results := make(chan *httptest.ResponseRecorder, 6)
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() { defer wg.Done(); results <- get(a, http.MethodGet) }()
	}
	wg.Wait()
	close(results)
	success := 0
	for w := range results {
		switch w.Code {
		case 200:
			success++
			parts := exportCheckpointParts(t, w.Body.Bytes())
			if !strings.Contains(parts["xl/worksheets/sheet1.xml"], "9007199254740993.125") {
				t.Fatal("incorrect download")
			}
		case 404:
		default:
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if success != 1 {
		t.Fatalf("%d downloads succeeded", success)
	}
	file, err := newSQLStageFile("expiry.xlsx")
	if err != nil {
		t.Fatal(err)
	}
	token, err := a.sqlDownloads.publish(file, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(file.Name()); os.IsNotExist(err) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := os.Stat(file.Name()); !os.IsNotExist(err) || a.sqlDownloads.take(token) != nil {
		t.Fatal("abandoned download still accessible", err)
	}
}

func TestSQLXLSXStageRecoversAfterProcessExit(t *testing.T) {
	const env = "EXCELLENS_TEST_XLSX_CRASH_ROOT"
	if root := os.Getenv(env); root != "" {
		configureTestStorage(root, os.Setenv)
		a := &App{}
		a.serveSQLXLSX(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/sheet/sql", nil), sqlXLSXDownload, func(begin func([]string) error, emit func(sqlResultRow) error) error {
			if err := begin([]string{"amount"}); err != nil {
				return err
			}
			v := "123.45"
			return emit(sqlResultRow{Values: []*string{&v}, Kinds: "n"})
		})
		for _, entry := range a.sqlDownloads.pending {
			fmt.Println("SQLSTAGE " + entry.file.Name())
			time.Sleep(time.Minute)
			return
		}
		t.Fatal("no staged XLSX")
	}
	root := isolateTestStorage(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestSQLXLSXStageRecoversAfterProcessExit$")
	cmd.Env = append(os.Environ(), env+"="+root)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	scanner := bufio.NewScanner(pipe)
	var file string
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "SQLSTAGE ") {
			file = strings.TrimPrefix(scanner.Text(), "SQLSTAGE ")
			break
		}
	}
	rel, err := filepath.Rel(workbook.DatabaseSnapshotRoot(), file)
	if err != nil || file == "" || !filepath.IsLocal(rel) {
		t.Fatal("unexpected stage", rel, err)
	}
	startup := func() {
		t.Helper()
		a, err := New()
		if err != nil {
			t.Fatal(err)
		}
		a.Close()
	}
	startup()
	if st, err := os.Stat(file); err != nil || st.Size() == 0 {
		t.Fatal("active stage was removed", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	startup()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("orphan still present", err)
	}
}
