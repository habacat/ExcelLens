package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"excellens/internal/i18n"
)

func TestSelectionErrorPreservesResponseCodeAndUsesCorrectTerm(t *testing.T) {
	for _, area := range []string{"calculator", "range", "selectionRows", "selectionStats"} {
		t.Run(area, func(t *testing.T) {
			rec := httptest.NewRecorder()
			key := i18n.Key("service." + area + ".invalidSelectionAddress")
			writeMessage(localizedResponse{ResponseWriter: rec, locale: "ru"}, http.StatusBadRequest, key)
			var response struct {
				Error string
				Code  string
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			legacyCode := "service." + area + ".selectedConstituencyAddressInvalid"
			if rec.Code != http.StatusBadRequest || rec.Header().Get("Content-Language") != "ru" ||
				response.Code != legacyCode || response.Error != "Недопустимый адрес выделенного диапазона" {
				t.Fatalf("invalid selection response = %d %v %+v", rec.Code, rec.Header(), response)
			}
		})
	}
}
