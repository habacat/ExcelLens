package editfile

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"excellens/internal/editdoc"
	"excellens/internal/formats"
	"excellens/internal/workbook"
)

func materializeTextRecords(ctx context.Context, dir string, doc *editdoc.Document, l TextLayout, src *workbook.EditSourceFile, change editdoc.Structure) (string, error) {
	if change.Sheet != l.Sheet {
		return "", ErrTarget
	}
	switch change.Kind {
	case "appendRecord":
		if l.Rows >= formats.EditTextRows || len(change.Record) == 0 || len(change.Record) > l.Columns {
			return "", ErrTarget
		}
		for _, v := range change.Record {
			if len(v) > formats.EditCellBytes {
				return "", ErrTarget
			}
		}
	case "deleteRecords":
		if len(change.TargetRows) == 0 || len(change.TargetRows) > formats.EditBatchCells || len(change.TargetRows) >= l.Rows {
			return "", ErrTarget
		}
		prev := 0
		for _, row := range change.TargetRows {
			if row <= prev || row > l.Rows {
				return "", ErrTarget
			}
			prev = row
		}
	default:
		return "", ErrTarget
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	out, err := os.CreateTemp(dir, ".writing-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(out.Name())
	result, err := writeTextRecords(ctx, &boundedCopy{ctx: ctx, file: out}, src, l, doc.Base.Source.Stamp, doc.Snapshot(), TextOptions{Encoding: "source"}, &change)
	if err == nil {
		_, err = out.Seek(0, io.SeekStart)
	}
	if err == nil {
		err = VerifyText(ctx, out, result)
	}
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err != nil {
		return "", err
	}
	next := filepath.Join(dir, "r"+strconv.FormatUint(doc.Revision+1, 10)+"."+doc.Base.Source.Format)
	if err = reserveRevision(ctx, doc, dir, next); err != nil {
		return "", err
	}
	if err = os.Rename(out.Name(), next); err != nil {
		return "", err
	}
	return next, nil
}
