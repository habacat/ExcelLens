package i18n

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var placeholder = regexp.MustCompile(`\{[a-zA-Z][a-zA-Z0-9]*\}`)

func TestCatalogsAndParameters(t *testing.T) {
	base := catalog(Default)
	for _, choice := range Choices() {
		t.Run(string(choice.Locale), func(t *testing.T) {
			messages := catalog(choice.Locale)
			if len(messages) != len(base) {
				t.Fatalf("catalog has %d messages, want %d", len(messages), len(base))
			}
			names := func(text string) []string {
				matches := placeholder.FindAllString(text, -1)
				slices.Sort(matches)
				return slices.Compact(matches)
			}
			for key, original := range base {
				message, exists := messages[key]
				if !exists || (original.plural == nil) != (message.plural == nil) {
					t.Errorf("missing message or incorrect message type for %s", key)
					continue
				}
				originalText := original.template(Default, nil)
				if message.plural == nil {
					if strings.TrimSpace(message.text) == "" || !slices.Equal(names(message.text), names(originalText)) {
						t.Errorf("empty message or incorrect placeholders for %s", key)
					}
					continue
				}
				if message.plural.Argument != original.plural.Argument {
					t.Errorf("incorrect plural argument for %s", key)
				}
				for category, form := range message.plural.Forms {
					if strings.TrimSpace(form) == "" || !slices.Equal(names(form), names(originalText)) {
						t.Errorf("empty plural form or incorrect placeholders for %s (%s)", key, category)
					}
				}
			}
		})
	}
}

func TestCardinalCatalogMessages(t *testing.T) {
	cases := []struct {
		locale Locale
		count  int
		want   string
	}{
		{"en", 0, "0 selected ranges"},
		{"en", 1, "1 selected range"},
		{"en", 2, "2 selected ranges"},
		{"ru", 0, "Выбрано 0 диапазонов"},
		{"ru", 1, "Выбран 1 диапазон"},
		{"ru", 2, "Выбраны 2 диапазона"},
		{"ru", 5, "Выбрано 5 диапазонов"},
		{"ru", 11, "Выбрано 11 диапазонов"},
		{"ru", 12, "Выбрано 12 диапазонов"},
		{"ru", 14, "Выбрано 14 диапазонов"},
		{"ru", 21, "Выбран 21 диапазон"},
		{"ru", 22, "Выбраны 22 диапазона"},
		{"ru", 25, "Выбрано 25 диапазонов"},
		{"ru", 112, "Выбрано 112 диапазонов"},
		{Default, 2, "2 处选区"},
		{"zh-Hant", 2, "已選取 2 個範圍"},
		{"ja", 2, "2 個の範囲を選択中"},
		{"ko", 2, "범위 2개 선택됨"},
	}
	for _, tc := range cases {
		if got := tc.locale.Text("ui.selection.rangeCount", Args{"count": tc.count}); got != tc.want {
			t.Errorf("%s count %d: got %q, want %q", tc.locale, tc.count, got, tc.want)
		}
	}
	locale := Locale("ru")
	const key = "native.cleanup.unusedCachesCleared"
	const want = "Удалены 22 группы неиспользуемого кэша книг. Кэш открытой книги сохранён."
	if got := locale.Text(key, Args{"count": int64(22)}); got != want {
		t.Errorf("native message = %q, want %q", got, want)
	}
}

func TestBrowserCatalogPreservesPluralForms(t *testing.T) {
	payload, err := Locale("ru").BrowserMessages(false)
	if err != nil {
		t.Fatal(err)
	}
	var messages map[Key]catalogMessage
	if err := json.Unmarshal(payload, &messages); err != nil {
		t.Fatal(err)
	}
	const key = "ui.sheets.cellsNotSaved"
	m := messages[key]
	if m.plural == nil || m.plural.Argument != "count" || m.plural.Forms["few"] != "Не сохранены {count} ячейки" {
		t.Fatalf("browser message does not preserve its plural argument and forms: %+v", m)
	}
}

func TestLocalizedCalculationDiagnosticsPreserveResultAndLimit(t *testing.T) {
	incomplete := Error("service.calculator.selectionContainsErrorValuesFormulas", Args{"errors": 2, "missing": 1})
	const english = "The selection contains errors: 2. Formulas without cached results: 1. No total was calculated."
	if got := Locale("en").ErrorText(incomplete); got != english {
		t.Errorf("incomplete total diagnostic = %q, want %q", got, english)
	}
	const korean = "한 번에 합계를 계산할 수 있는 셀은 한 선택 범위당 최대 400만 개입니다. 범위를 나누어 계산하세요."
	if got := Locale("ko").Text("service.calculator.maximumNumberCellsSingleChoice"); got != korean {
		t.Errorf("selection limit diagnostic = %q, want %q", got, korean)
	}
}

func TestLocalizedErrorPreservesCauseAndLiteralParameter(t *testing.T) {
	cause := errors.New("diagnostic <file> {detail}")
	err := Wrap("service.language.saveFailed", cause)
	if !errors.Is(err, cause) || ErrorKey(err) != "service.language.saveFailed" {
		t.Fatal("wrapping lost the error identity")
	}
	const want = "Could not save the interface language: diagnostic <file> {detail}"
	if got := Locale("en").ErrorText(err); got != want {
		t.Fatalf("ErrorText = %q, want %q", got, want)
	}
}

func TestFormatTemplateAndIntegerPluralTypes(t *testing.T) {
	cases := []struct {
		tmpl string
		args Args
		want string
	}{
		{"plain text", Args{"a": 1}, "plain text"},
		{"{a} + {b} = {c}", Args{"a": "{b}", "b": 2}, "{b} + 2 = {c}"},
		{"keep {} {1bad} {unclosed", Args{"1bad": "x"}, "keep {} {1bad} {unclosed"},
		{"{x}", nil, "{x}"},
	}
	for _, tc := range cases {
		if got := formatTemplate(tc.tmpl, tc.args); got != tc.want {
			t.Errorf("formatTemplate(%q) = %q, want %q", tc.tmpl, got, tc.want)
		}
	}
	for _, v := range []any{int8(2), int16(2), int32(2), int64(2), uint(2), uint8(2), uint16(2), uint32(2), uint64(2)} {
		if got := cardinalCategory("ru", v); got != "few" {
			t.Errorf("cardinalCategory(ru, %T(%v)) = %q, want few", v, v, got)
		}
	}
	if got := cardinalCategory("ru", -1); got != "other" {
		t.Errorf("negative count category = %q, want other", got)
	}
	var msg catalogMessage
	if err := msg.UnmarshalJSON(nil); err == nil {
		t.Fatal("expected error for empty catalogMessage JSON")
	}
}
