package server

import (
	"bufio"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"excellens/internal/analysis"
	"excellens/internal/formats"
	"excellens/internal/i18n"
	"excellens/internal/taskmanager"
)

type sqlRowStream func(begin func([]string) error, emit func(sqlResultRow) error) error
type sqlRawRowStream func(begin func([]string) error, emit func(values []string, kinds string, uncached []int) error) error

func (a *App) serveSQLXLSX(w http.ResponseWriter, r *http.Request, output string, stream sqlRowStream) {
	a.serveSQLXLSXRaw(w, r, output, func(begin func([]string) error, emit func(values []string, kinds string, uncached []int) error) error {
		var values []string
		return stream(func(cols []string) error {
			values = make([]string, len(cols))
			return begin(cols)
		}, func(row sqlResultRow) error {
			if len(row.Values) != len(values) {
				return errors.New("inconsistent SQL result schema")
			}
			for i, v := range row.Values {
				if v == nil {
					values[i] = ""
				} else {
					values[i] = *v
				}
			}
			return emit(values, row.Kinds, row.Uncached)
		})
	})
}

func (a *App) serveSQLXLSXRaw(w http.ResponseWriter, r *http.Request, output string, stream sqlRawRowStream) {
	var commit func(*taskmanager.Lease[*sqlStagedDownload], time.Duration) (string, error)
	var releaseSlot func()
	if output == sqlXLSXDownload {
		var err error
		commit, releaseSlot, err = a.sqlDownloads.reserve()
		if err != nil {
			writeFailure(w, sqlStageErrorStatus(err), err)
			return
		}
		defer releaseSlot()
	}

	if err := a.preflightSQLStageSpace(); err != nil {
		status := http.StatusInternalServerError
		if i18n.ErrorKey(err) == "diagnostic.localstore.space.insufficientDiskSpaceRequiredAvailable" {
			status = http.StatusInsufficientStorage
		}
		writeFailure(w, status, err)
		return
	}

	file, err := newSQLStageFile("result.xlsx")
	if err != nil {
		writeFailure(w, http.StatusInternalServerError, err)
		return
	}
	budget := a.sqlDownloadStageBudget()
	reservation := budget.NewReservation()
	owned := true
	defer func() {
		if owned {
			file.discard()
			reservation.Release()
		}
	}()

	fileLimit := a.sqlXLSXFileLimitBytes()
	budgetLimit := formats.SQLDownloadStageBytes
	if budget != nil {
		budgetLimit = budget.Limit()
	}
	hasher := sha256.New()
	stageWriter := &sqlStageWriter{
		file:           file,
		dir:            file.dir,
		fileLimit:      fileLimit,
		fileLimitErr:   i18n.Error("service.sqlDownload.fileSizeLimitExceeded", i18n.Args{"limit": formatByteLimit(fileLimit)}),
		reservation:    reservation,
		budgetFullErr:  i18n.Error("service.sqlDownload.stageBudgetExceeded", i18n.Args{"limit": formatByteLimit(budgetLimit)}),
		onBudgetFull:   a.evictCompletedSQLDownload,
		hash:           hasher,
		minFree:        uint64(formats.SQLStageMinFreeBytes),
		checkSpace:     a.sqlStageSpaceCheck(),
		lastSpaceCheck: time.Now(),
		nextSpaceBytes: sqlStageSpaceCheckBytes,
	}
	bufWriter := bufio.NewWriterSize(stageWriter, 64<<10)

	var x *analysis.SQLXLSXWriter
	var colCount int
	err = stream(func(cols []string) error {
		var err error
		x, err = analysis.NewSQLXLSXWriter(bufWriter, cols)
		colCount = len(cols)
		return err
	}, func(values []string, kinds string, uncached []int) error {
		if err := r.Context().Err(); err != nil {
			return err
		}
		if x == nil || len(values) != colCount {
			return errors.New("inconsistent SQL result schema")
		}
		if len(uncached) != 0 {
			return fmt.Errorf("query result contains formulas without saved values")
		}
		return x.WriteRow(values, kinds)
	})
	if err == nil {
		if x == nil {
			err = errors.New("query did not return column definitions")
		} else {
			err = x.Close()
		}
	}
	if err == nil {
		err = bufWriter.Flush()
	}
	if err == nil {
		err = file.Sync()
	}
	if err == nil {
		err = file.closeWriter()
	}
	if err != nil {
		writeFailure(w, sqlStageErrorStatus(err), err)
		return
	}
	if r.Context().Err() != nil {
		return
	}

	staged := &sqlStagedDownload{
		path:    file.path,
		size:    stageWriter.size,
		etag:    fmt.Sprintf("\"%x\"", hasher.Sum(nil)),
		modTime: time.Now().UTC().Truncate(time.Second),
	}
	lease := taskmanager.NewLease(staged, func() {
		file.discard()
		reservation.Release()
	})
	owned = false

	if output == sqlXLSXDownload {
		token, err := commit(lease, sqlDownloadLifetime)
		if err != nil {
			lease.Close()
			writeFailure(w, sqlStageErrorStatus(err), err)
			return
		}
		q := url.Values{"ticket": {token}}
		if session := r.Header.Get("X-ExcelLens-Session"); session != "" {
			q.Set("session", session)
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, map[string]string{"downloadUrl": sqlDownloadPath + "?" + q.Encode()})
		return
	}

	defer lease.Close()
	rd, err := os.Open(staged.path)
	if err != nil {
		writeFailure(w, http.StatusInternalServerError, err)
		return
	}
	defer rd.Close()
	serveSQLFile(w, r, staged, rd)
}

func serveSQLFile(w http.ResponseWriter, r *http.Request, staged *sqlStagedDownload, content io.ReadSeeker) {
	w.Header().Set("Cache-Control", "no-store")
	if staged.etag != "" {
		w.Header().Set("ETag", staged.etag)
	}
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", `attachment; filename="ExcelLens-SQL.xlsx"`)
	http.ServeContent(w, r, "ExcelLens-SQL.xlsx", staged.modTime, content)
}
