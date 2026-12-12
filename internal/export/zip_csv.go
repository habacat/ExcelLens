package export

import (
	"archive/zip"
	"context"
	"io"
	"strings"
	"time"

	"excellens/internal/workbook"
)

func writeCSVArchive(ctx context.Context, dst io.Writer, wb *workbook.Workbook, selections []Selection, opts Options, report Tick) error {
	zw := zip.NewWriter(dst)
	registerFastDeflate(zw)
	names := csvArchiveNames(selections)
	for i, s := range selections {
		if err := ctx.Err(); err != nil {
			return err
		}
		item, err := zw.Create(names[i])
		if err != nil {
			return err
		}
		csv := opts
		csv.Format = "csv"
		if err := writeText(ctx, item, wb, s, csv, report); err != nil {
			return err
		}
	}
	body, err := csvArchiveManifest(wb.DisplayName, wb.Fingerprint, selections, opts, names, time.Now())
	if err != nil {
		return err
	}
	f, err := zw.Create("_ExcelLens_manifest.json")
	if err != nil {
		return err
	}
	if _, err := f.Write(body); err != nil {
		return err
	}
	return zw.Close()
}
func safePartName(name string) string {
	n := strings.Map(func(r rune) rune {
		if strings.ContainsRune("\\/:*?\"<>|", r) || r < 32 {
			return '_'
		}
		return r
	}, name)
	n = strings.Trim(n, " .")
	if n == "" {
		return "Sheet"
	}
	if len([]rune(n)) > 72 {
		n = string([]rune(n)[:72])
	}
	stem := strings.ToUpper(strings.SplitN(n, ".", 2)[0])
	switch stem {
	case "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9", "COM¹", "COM²", "COM³", "LPT¹", "LPT²", "LPT³":
		n = "_" + n
	}
	return n
}
