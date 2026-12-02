// Package zipread configures the read path of large OOXML archive parts.
package zipread

import (
	"archive/zip"
	"bufio"
	"errors"
	"io"
	"sync"

	"github.com/klauspost/compress/flate"
)

// UseDeflate retains archive/zip's size, descriptor and CRC checks. The
// decompressor is registered only on this reader, before it is shared.
func UseDeflate(archive *zip.Reader) {
	archive.RegisterDecompressor(zip.Deflate, openInflater)
}

type inflateState struct {
	input *bufio.Reader
	flate io.ReadCloser
}

var inflaters sync.Pool

func openInflater(src io.Reader) io.ReadCloser {
	state, _ := inflaters.Get().(*inflateState)
	if state == nil {
		input := bufio.NewReaderSize(src, 64<<10)
		state = &inflateState{input: input, flate: flate.NewReader(input)}
	} else {
		state.input.Reset(src)
		// This implementation always succeeds for a fresh stream and nil dictionary.
		_ = state.flate.(flate.Resetter).Reset(state.input, nil)
	}
	return &inflateReader{state: state}
}

type inflateReader struct {
	mu    sync.Mutex
	state *inflateState
}

func (r *inflateReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == nil {
		return 0, errors.New("ZIP decompressor is closed")
	}
	return r.state.flate.Read(p)
}

func (r *inflateReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state == nil {
		return nil
	}
	state := r.state
	r.state = nil
	err := state.flate.Close()
	state.input.Reset(nil)
	inflaters.Put(state)
	return err
}
