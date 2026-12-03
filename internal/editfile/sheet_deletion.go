package editfile

import (
	"archive/zip"
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"excellens/internal/opc"
	"excellens/internal/workbook"
	"excellens/internal/zipread"
)

// The recalculation graph must be built against the new set of ZIP parts.
// Excel stores a deleted sheet reference as #REF! in a cell formula.
func (p *xlsxPackage) writeSheetDeletion(ctx context.Context, dst io.Writer, updates map[string][]byte, views map[string][]xmlPatch) (opc.Receipt, error) {
	var out opc.Receipt
	dir := ""
	switch w := dst.(type) {
	case *bufferedCopy:
		if w.copy != nil && w.copy.file != nil {
			dir = filepath.Dir(w.copy.file.Name())
		}
	case *boundedCopy:
		if w.file != nil {
			dir = filepath.Dir(w.file.Name())
		}
	case *os.File:
		dir = filepath.Dir(w.Name())
	}
	write := func(w io.Writer) (opc.Receipt, error) { return p.writePatchedValueStructure(ctx, w, updates, views) }
	err := withWrittenStructure(ctx, dir, write, func(next *xlsxPackage, file *workbook.EditSourceFile) error {
		book, err := next.readPart(ctx, workbookPart)
		if err != nil {
			return err
		}
		out, err = next.finishCellStructure(ctx, dst, file, map[string][]byte{workbookPart: book}, nil)
		return err
	})
	return out, err
}

// Validate the written package before another operation binds styles, sheet IDs
// or rules from it. The caller publishes only the final transaction.
func (p *xlsxPackage) withRevisedFile(ctx context.Context, dir string, updates map[string][]byte, run func(*xlsxPackage, *workbook.EditSourceFile) error) error {
	return withWrittenStructure(ctx, dir, func(w io.Writer) (opc.Receipt, error) { return p.writeValueStructure(ctx, w, updates) }, run)
}

func withWrittenStructure(ctx context.Context, dir string, write func(io.Writer) (opc.Receipt, error), run func(*xlsxPackage, *workbook.EditSourceFile) error) error {
	f, err := os.CreateTemp(dir, ".excellens-edit-*.xlsx")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	out := &boundedCopy{ctx: ctx, file: f}
	bufOut := bufio.NewWriterSize(out, 256<<10)
	receipt, err := write(bufOut)
	if err == nil {
		err = bufOut.Flush()
	}
	if err == nil {
		var z *zip.Reader
		z, err = zip.NewReader(f, out.bytes)
		if err == nil {
			zipread.UseDeflate(z)
			err = receipt.Verify(ctx, z)
		}
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	file, err := workbook.OpenEditSource(f.Name())
	if err != nil {
		return err
	}
	defer file.Close()
	next, err := openStructurePackage(ctx, file)
	if err != nil {
		return err
	}
	return run(next, file)
}
