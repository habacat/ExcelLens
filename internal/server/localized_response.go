package server

import (
	"io"
	"net/http"

	"excellens/internal/i18n"
)

type localizedResponse struct {
	http.ResponseWriter
	locale i18n.Locale
}

func (w localizedResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Preserve the HTTP writer's file-transfer path for verified downloads.
func (w localizedResponse) ReadFrom(src io.Reader) (int64, error) {
	return io.Copy(w.ResponseWriter, src)
}

func responseLocale(w http.ResponseWriter) i18n.Locale {
	for w != nil {
		if localized, ok := w.(localizedResponse); ok {
			return localized.locale
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		w = unwrapper.Unwrap()
	}
	return i18n.Default
}

func writeMessage(w http.ResponseWriter, status int, key i18n.Key, args ...i18n.Args) {
	writeFailure(w, status, i18n.Error(key, args...))
}

// Carry forward the response codes previously emitted for these validation errors.
var legacySelectionErrorCodes = map[i18n.Key]i18n.Key{
	"service.calculator.invalidSelectionAddress":     "service.calculator.selectedConstituencyAddressInvalid",
	"service.range.invalidSelectionAddress":          "service.range.selectedConstituencyAddressInvalid",
	"service.selectionRows.invalidSelectionAddress":  "service.selectionRows.selectedConstituencyAddressInvalid",
	"service.selectionStats.invalidSelectionAddress": "service.selectionStats.selectedConstituencyAddressInvalid",
}

func writeFailure(w http.ResponseWriter, status int, err error) {
	locale := responseLocale(w)
	code := i18n.ErrorKey(err)
	if legacy, ok := legacySelectionErrorCodes[code]; ok {
		code = legacy
	}
	w.Header().Set("Content-Language", string(locale))
	writeJSONStatus(w, status, struct {
		Error string   `json:"error"`
		Code  i18n.Key `json:"code,omitempty"`
	}{Error: locale.ErrorText(err), Code: code})
}
