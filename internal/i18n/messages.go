package i18n

import (
	"embed"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

//go:embed catalogs/*.json
var files embed.FS

type Key string
type Args map[string]any

type Message struct {
	Key  Key
	Args Args
}

func (m Message) Text(locale Locale) string {
	if m.Key == "" {
		return ""
	}
	return locale.Text(m.Key, m.Args)
}

type catalogMessage struct {
	text   string
	plural *pluralMessage
}

type pluralMessage struct {
	Argument string            `json:"plural"`
	Forms    map[string]string `json:"forms"`
}

func (m *catalogMessage) UnmarshalJSON(data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("empty catalog message")
	}
	if data[0] == '"' {
		return json.Unmarshal(data, &m.text)
	}
	var plural pluralMessage
	if err := json.Unmarshal(data, &plural); err != nil {
		return err
	}
	if plural.Argument == "" || plural.Forms["other"] == "" {
		return fmt.Errorf("plural message requires an argument and an other form")
	}
	m.plural = &plural
	return nil
}

func (m catalogMessage) template(locale Locale, args Args) string {
	if m.plural == nil {
		return m.text
	}
	if form := m.plural.Forms[cardinalCategory(locale, args[m.plural.Argument])]; form != "" {
		return form
	}
	return m.plural.Forms["other"]
}

var catalogs = func() map[Locale]func() map[Key]catalogMessage {
	result := make(map[Locale]func() map[Key]catalogMessage, len(choices))
	for _, choice := range choices {
		result[choice.Locale] = sync.OnceValue(func() map[Key]catalogMessage {
			data, err := files.ReadFile("catalogs/" + string(choice.Locale) + ".json")
			if err != nil {
				panic(err)
			}
			var messages map[Key]catalogMessage
			if err := json.Unmarshal(data, &messages); err != nil {
				panic(fmt.Errorf("load %s message catalog: %w", choice.Locale, err))
			}
			return messages
		})
	}
	return result
}()

func catalog(locale Locale) map[Key]catalogMessage {
	if load := catalogs[locale]; load != nil {
		return load()
	}
	return catalogs[Default]()
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isASCIIAlnum(b byte) bool {
	return isASCIIAlpha(b) || (b >= '0' && b <= '9')
}

// formatTemplate expands {name} tokens in one linear pass without re-scanning
// substituted values.
func formatTemplate(tmpl string, values Args) string {
	first := strings.IndexByte(tmpl, '{')
	if first < 0 || len(values) == 0 {
		return tmpl
	}
	var out strings.Builder
	out.Grow(len(tmpl))
	pos := 0
	for i := first; i < len(tmpl); {
		if tmpl[i] != '{' {
			next := strings.IndexByte(tmpl[i:], '{')
			if next < 0 {
				break
			}
			i += next
		}
		if i+2 < len(tmpl) && isASCIIAlpha(tmpl[i+1]) {
			j := i + 2
			for j < len(tmpl) && isASCIIAlnum(tmpl[j]) {
				j++
			}
			if j < len(tmpl) && tmpl[j] == '}' {
				if value, ok := values[tmpl[i+1:j]]; ok {
					out.WriteString(tmpl[pos:i])
					out.WriteString(fmt.Sprint(value))
					pos = j + 1
					i = pos
					continue
				}
			}
		}
		i++
	}
	if pos == 0 {
		return tmpl
	}
	out.WriteString(tmpl[pos:])
	return out.String()
}

// Text formats one catalog entry. Substituted values are never parsed as
// placeholders; callers choose the escaping appropriate to their output.
func (locale Locale) Text(key Key, args ...Args) string {
	message, ok := catalog(locale)[key]
	if !ok {
		locale = Default
		message, ok = catalog(locale)[key]
		if !ok {
			return string(key)
		}
	}
	if len(args) == 0 || args[0] == nil {
		return message.template(locale, nil)
	}
	return formatTemplate(message.template(locale, args[0]), args[0])
}

// Stage renders the application stage IDs stored with jobs. Old history can
// still contain previously recorded prose, which is shown as stored.
func (locale Locale) Stage(value string) string {
	if strings.HasPrefix(value, "stage.") {
		return locale.Text(Key(value))
	}
	return value
}

// BrowserMessages supplies only the catalog entries used by the current page.
func (locale Locale) BrowserMessages(recovery bool) ([]byte, error) {
	messages := make(map[Key]any)
	for key, value := range catalog(locale) {
		name := string(key)
		if !strings.HasPrefix(name, "ui.") {
			continue
		}
		if recovery && !strings.HasPrefix(name, "ui.storageRecovery.") && !strings.HasPrefix(name, "ui.common.") {
			continue
		}
		if value.plural != nil {
			messages[key] = value.plural
		} else {
			messages[key] = value.text
		}
	}
	return json.Marshal(messages)
}
