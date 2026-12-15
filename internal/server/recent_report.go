package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"excellens/internal/fileidentity"
	"excellens/internal/formats"
	"excellens/internal/workbook"
)

const auditReportKind = "audit-csv-v1"

// Old releases have no source kind. Only the two managed report producers in
// the application export directory used this naming pattern. Never infer a
// verified report from a filename or an ordinary content fingerprint.
var legacyReportName = regexp.MustCompile(`_(版本比较|异常逐项跟踪)_[0-9]{8}_[0-9]{6}_[a-f0-9]{6}\.csv$`)

func legacyReportPath(path string) bool {
	return legacyReportName.MatchString(filepath.Base(path)) && recentID(filepath.Dir(path)) == recentID(ExportDir())
}

func (item recentEntry) requiresReportProof() bool {
	return item.AuditProof != "" || (item.SourceKind != "" && item.SourceKind != "file") ||
		(item.SourceKind == "" && legacyReportPath(item.Path))
}

// A 1 GiB report has 4096 block digests. Persist their ordered commitment
// instead of putting the manifest itself into the 256 KiB recent-file store.
func reportManifest(p *exportProof) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s/%d/%d/%d/%d/", auditReportKind, exportBlockBytes, p.info.Size(), p.info.ModTime().UnixNano(), p.hint)
	for i := range p.blocks {
		h.Write(p.blocks[i][:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (a *App) reopenRecentReport(ctx context.Context, item recentEntry) (*workbook.Workbook, error) {
	if item.SourceKind != auditReportKind || len(item.AuditProof) != 2*sha256.Size || item.Database || item.ArchivePath != "" || item.FileSize <= 0 || item.FileSize > formats.AuditReportBytes {
		return nil, os.ErrInvalid
	}
	f, _, err := fileidentity.Open(item.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != item.FileSize {
		return nil, os.ErrInvalid
	}
	release := a.lockCacheRead()
	defer release()
	// Hash the very same bounded stream used for the preview and fingerprint.
	// Nothing is published until both identities and the path have been checked.
	digest := newExportDigest()
	source := &batchContextReader{ctx: ctx, r: io.LimitReader(f, info.Size())}
	var proof *exportProof
	wb, err := workbook.OpenVerifiedCSV(item.Path, info, io.TeeReader(source, digest), func() (io.ReadSeekCloser, error) {
		return openReportReader(context.Background(), item.Path, proof)
	})
	if err != nil {
		return nil, err
	}
	proof = digest.finish(info)
	proof.hint = fileidentity.ChangeHint(f, info)
	current, err := os.Stat(item.Path)
	if err != nil || !os.SameFile(info, current) || current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) ||
		wb.Fingerprint != item.Fingerprint || reportManifest(proof) != item.AuditProof {
		return nil, os.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	unpin := a.pinWorkbooks(wb)
	defer unpin()
	release()
	wb.SetDisplayName(item.Name)
	a.closeArchive()
	a.replaceWorkbook(wb)
	a.recordRecentSource(wb, item.AuditProof)
	return wb, nil
}
