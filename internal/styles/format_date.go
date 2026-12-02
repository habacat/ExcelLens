package styles

import (
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

var (
	epoch1904Unix      = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	epoch1899Dec31Unix = time.Date(1899, 12, 31, 0, 0, 0, 0, time.UTC).Unix()
	epoch1899Dec30Unix = time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC).Unix()
	epoch1900Feb28Unix = time.Date(1900, 2, 28, 0, 0, 0, 0, time.UTC).Unix()
)

var (
	shortMonthNames   = [13]string{"", "Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}
	longMonthNames    = [13]string{"", "January", "February", "March", "April", "May", "June", "July", "August", "September", "October", "November", "December"}
	shortWeekdayNames = [7]string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}
	longWeekdayNames  = [7]string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
)

type compiledDateCacheEntry struct {
	format string
	ops    []compiledDateOp
}

var compiledDateCache [64]atomic.Pointer[compiledDateCacheEntry]

func cachedDateOps(format string) []compiledDateOp {
	slot := hashFormatKey(0, format) & uint32(len(compiledDateCache)-1)
	if e := compiledDateCache[slot].Load(); e != nil && e.format == format {
		return e.ops
	}
	ops, _ := compileDateOps(format)
	compiledDateCache[slot].Store(&compiledDateCacheEntry{format: format, ops: ops})
	return ops
}

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func IsDateFormat(format string) bool {
	var b strings.Builder
	quoted := false
	for i := 0; i < len(format); {
		c := format[i]
		if c == '\\' || c == '_' || c == '*' {
			i++
			if i < len(format) {
				_, size := utf8.DecodeRuneInString(format[i:])
				i += size
			}
			continue
		}
		if c == '"' {
			quoted = !quoted
			i++
			continue
		}
		if quoted {
			i++
			continue
		}
		if c == '[' {
			if end := strings.IndexByte(format[i+1:], ']'); end >= 0 {
				content := strings.ToLower(format[i+1 : i+1+end])
				if content == "h" || content == "hh" || content == "m" || content == "mm" || content == "s" || content == "ss" {
					return true
				}
				i += end + 2
				continue
			}
		}
		b.WriteByte(asciiLowerByte(c))
		i++
	}
	v := b.String()
	return strings.Contains(v, "y") || strings.Contains(v, "d") || strings.Contains(v, "h") || strings.Contains(v, "s") || strings.Contains(v, "m")
}

func appendTwoDigits(dst []byte, v int) []byte {
	return append(dst, byte('0'+v/10), byte('0'+v%10))
}

func appendFourDigits(dst []byte, v int) []byte {
	if v >= 0 && v <= 9999 {
		return append(dst,
			byte('0'+v/1000),
			byte('0'+(v/100)%10),
			byte('0'+(v/10)%10),
			byte('0'+v%10),
		)
	}
	return strconv.AppendInt(dst, int64(v), 10)
}

func appendSmallInt(dst []byte, v int) []byte {
	if v >= 0 && v < 10 {
		return append(dst, byte('0'+v))
	}
	if v >= 10 && v < 100 {
		return append(dst, byte('0'+v/10), byte('0'+v%10))
	}
	return strconv.AppendInt(dst, int64(v), 10)
}

func FormatCustomDate(serial float64, format string, date1904 bool) string {
	return formatCompiledDate(serial, cachedDateOps(format), date1904)
}

func formatCompiledDate(serial float64, ops []compiledDateOp, date1904 bool) string {
	if math.IsNaN(serial) || math.IsInf(serial, 0) || serial < 0 || serial > 2958465 {
		return strconv.FormatFloat(serial, 'f', -1, 64)
	}
	base := ExcelSerialTime(serial, date1904)
	year, month, day := base.Date()
	hour, minute, second := base.Clock()
	fakeLeapDay := !date1904 && serial >= 60 && serial < 61 && day == 28
	totalSeconds := int64(math.Round(serial * 86400))

	var buf [64]byte
	out := buf[:0]
	for _, op := range ops {
		switch op.kind {
		case dateOpLiteral:
			out = append(out, op.literal...)
		case dateOpElapsedH:
			out = strconv.AppendInt(out, totalSeconds/3600, 10)
		case dateOpElapsedHH:
			hours := totalSeconds / 3600
			if hours < 10 {
				out = append(out, '0')
			}
			out = strconv.AppendInt(out, hours, 10)
		case dateOpElapsedM:
			out = strconv.AppendInt(out, totalSeconds/60, 10)
		case dateOpElapsedMM:
			minutes := totalSeconds / 60
			if minutes < 10 {
				out = append(out, '0')
			}
			out = strconv.AppendInt(out, minutes, 10)
		case dateOpElapsedS:
			out = strconv.AppendInt(out, totalSeconds, 10)
		case dateOpElapsedSS:
			if totalSeconds < 10 {
				out = append(out, '0')
			}
			out = strconv.AppendInt(out, totalSeconds, 10)
		case dateOpAMPM:
			if hour < 12 {
				out = append(out, 'A', 'M')
			} else {
				out = append(out, 'P', 'M')
			}
		case dateOpAP:
			if hour < 12 {
				out = append(out, op.amByte)
			} else {
				out = append(out, op.pmByte)
			}
		case dateOpYear4:
			out = appendFourDigits(out, year)
		case dateOpYear2:
			out = appendTwoDigits(out, year%100)
		case dateOpWeekdayLong:
			out = append(out, longWeekdayNames[base.Weekday()]...)
		case dateOpWeekdayShort:
			out = append(out, shortWeekdayNames[base.Weekday()]...)
		case dateOpDay2:
			if fakeLeapDay {
				out = append(out, '2', '9')
			} else {
				out = appendTwoDigits(out, day)
			}
		case dateOpDay1:
			if fakeLeapDay {
				out = append(out, '2', '9')
			} else {
				out = appendSmallInt(out, day)
			}
		case dateOpHour12_2:
			h := hour % 12
			if h == 0 {
				h = 12
			}
			out = appendTwoDigits(out, h)
		case dateOpHour12_1:
			h := hour % 12
			if h == 0 {
				h = 12
			}
			out = appendSmallInt(out, h)
		case dateOpHour24:
			out = appendTwoDigits(out, hour)
		case dateOpSec2:
			out = appendTwoDigits(out, second)
		case dateOpSec1:
			out = appendSmallInt(out, second)
		case dateOpMin2:
			out = appendTwoDigits(out, minute)
		case dateOpMin1:
			out = appendSmallInt(out, minute)
		case dateOpMonthLong:
			out = append(out, longMonthNames[month]...)
		case dateOpMonthShort:
			out = append(out, shortMonthNames[month]...)
		case dateOpMonth2:
			out = appendTwoDigits(out, int(month))
		case dateOpMonth1:
			out = appendSmallInt(out, int(month))
		}
	}
	return string(out)
}

func FormatHasToken(format string, wanted byte) bool {
	return firstFormatToken(format, wanted) >= 0
}

func firstFormatToken(format string, wanted byte) int {
	want := asciiLowerByte(wanted)
	quoted := false
	for i := 0; i < len(format); {
		c := format[i]
		if c == '\\' || c == '_' || c == '*' {
			i++
			if i < len(format) {
				_, size := utf8.DecodeRuneInString(format[i:])
				i += size
			}
			continue
		}
		if c == '"' {
			quoted = !quoted
			i++
			continue
		}
		if quoted {
			i++
			continue
		}
		if c == '[' {
			if end := strings.IndexByte(format[i+1:], ']'); end >= 0 {
				i += end + 2
				continue
			}
		}
		if asciiLowerByte(c) == want {
			return i
		}
		i++
	}
	return -1
}

// GridShortDate supplies the regional spelling of Excel's built-ins to the
// grid. Exported display text and source inspection retain their stable form.
func GridShortDate(id int, numFmts map[int]string) string {
	if (id == 14 || id == 22) && numFmts[id] == "" && localShortDate != "yyyy-mm-dd" {
		return localShortDate
	}
	return ""
}

func FormatExcelDate(serial float64, date1904 bool, fmtID int) string {
	if math.IsNaN(serial) || math.IsInf(serial, 0) || serial < 0 || serial > 2958465 {
		return strconv.FormatFloat(serial, 'f', -1, 64)
	}
	var buf [32]byte
	out := buf[:0]
	switch fmtID {
	case 46:
		seconds := int64(math.Round(serial * 86400))
		out = strconv.AppendInt(out, seconds/3600, 10)
		out = append(out, ':')
		out = appendTwoDigits(out, int(seconds/60%60))
		out = append(out, ':')
		out = appendTwoDigits(out, int(seconds%60))
		return string(out)
	case 47:
		tenths := int64(math.Round(serial * 864000))
		out = appendTwoDigits(out, int(tenths/600%60))
		out = append(out, ':')
		out = appendTwoDigits(out, int(tenths/10%60))
		out = append(out, '.', byte('0'+tenths%10))
		return string(out)
	}
	t := ExcelSerialTime(serial, date1904)
	year, month, day := t.Date()
	fakeLeapDay := !date1904 && serial >= 60 && serial < 61 && day == 28
	switch fmtID {
	case 15:
		if fakeLeapDay {
			out = append(out, '2', '9')
		} else {
			out = appendSmallInt(out, day)
		}
		out = append(out, '-')
		out = append(out, shortMonthNames[month]...)
		out = append(out, '-')
		out = appendTwoDigits(out, year%100)
		return string(out)
	case 16:
		if fakeLeapDay {
			out = append(out, '2', '9')
		} else {
			out = appendSmallInt(out, day)
		}
		out = append(out, '-')
		out = append(out, shortMonthNames[month]...)
		return string(out)
	case 17:
		out = append(out, shortMonthNames[month]...)
		out = append(out, '-')
		out = appendTwoDigits(out, year%100)
		return string(out)
	case 18:
		hour, minute, _ := t.Clock()
		h := hour % 12
		if h == 0 {
			h = 12
		}
		out = appendSmallInt(out, h)
		out = append(out, ':')
		out = appendTwoDigits(out, minute)
		if hour < 12 {
			out = append(out, ' ', 'A', 'M')
		} else {
			out = append(out, ' ', 'P', 'M')
		}
		return string(out)
	case 19:
		hour, minute, second := t.Clock()
		h := hour % 12
		if h == 0 {
			h = 12
		}
		out = appendSmallInt(out, h)
		out = append(out, ':')
		out = appendTwoDigits(out, minute)
		out = append(out, ':')
		out = appendTwoDigits(out, second)
		if hour < 12 {
			out = append(out, ' ', 'A', 'M')
		} else {
			out = append(out, ' ', 'P', 'M')
		}
		return string(out)
	case 20:
		hour, minute, _ := t.Clock()
		out = appendTwoDigits(out, hour)
		out = append(out, ':')
		out = appendTwoDigits(out, minute)
		return string(out)
	case 21:
		hour, minute, second := t.Clock()
		out = appendTwoDigits(out, hour)
		out = append(out, ':')
		out = appendTwoDigits(out, minute)
		out = append(out, ':')
		out = appendTwoDigits(out, second)
		return string(out)
	case 22:
		hour, minute, _ := t.Clock()
		if fakeLeapDay {
			out = append(out, "1900-02-29 "...)
		} else {
			out = appendFourDigits(out, year)
			out = append(out, '-')
			out = appendTwoDigits(out, int(month))
			out = append(out, '-')
			out = appendTwoDigits(out, day)
			out = append(out, ' ')
		}
		out = appendTwoDigits(out, hour)
		out = append(out, ':')
		out = appendTwoDigits(out, minute)
		return string(out)
	case 45:
		_, minute, second := t.Clock()
		out = appendTwoDigits(out, minute)
		out = append(out, ':')
		out = appendTwoDigits(out, second)
		return string(out)
	default:
		if fakeLeapDay {
			return "1900-02-29"
		}
		out = appendFourDigits(out, year)
		out = append(out, '-')
		out = appendTwoDigits(out, int(month))
		out = append(out, '-')
		out = appendTwoDigits(out, day)
		return string(out)
	}
}

func ExcelSerialTime(serial float64, date1904 bool) time.Time {
	whole := int64(math.Floor(serial))
	fraction := serial - float64(whole)
	if whole >= -10000000 && whole <= 10000000 {
		seconds := int64(math.Round(fraction * 86400))
		if !date1904 && whole == 60 {
			return time.Unix(epoch1900Feb28Unix+seconds, 0).UTC()
		}
		var baseUnix int64
		if date1904 {
			baseUnix = epoch1904Unix
		} else if whole < 60 {
			baseUnix = epoch1899Dec31Unix
		} else {
			baseUnix = epoch1899Dec30Unix
		}
		return time.Unix(baseUnix+whole*86400+seconds, 0).UTC()
	}
	var base time.Time
	if date1904 {
		base = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)
	} else if whole < 60 {
		base = time.Date(1899, 12, 31, 0, 0, 0, 0, time.UTC)
	} else {
		base = time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
	}
	t := base.AddDate(0, 0, int(whole))
	seconds := int64(math.Round(fraction * 86400))
	if seconds >= 86400 {
		t = t.AddDate(0, 0, 1)
		seconds = 0
	}
	return t.Add(time.Duration(seconds) * time.Second)
}

// CalendarDateNumberFormat distinguishes calendar dates (including date and
// time) from clocks and elapsed durations for Excel's formula-entry rules.
func CalendarDateNumberFormat(id int, code string) bool {
	if code == "" {
		switch id {
		case 14, 15, 16, 17, 22, 27, 28, 29, 30, 31, 36, 50, 51, 52, 53, 54, 57, 58, 71, 72, 73, 74, 75, 78:
			return true
		}
		return false
	}
	section := strings.ToLower(SplitFormatSections(code)[0])
	var tokens []byte
	quoted := false
	for i := 0; i < len(section); i++ {
		c := section[i]
		switch {
		case c == '"':
			quoted = !quoted
		case quoted:
			continue
		case c == '\\' || c == '_' || c == '*':
			i++
		case c == '[':
			end := strings.IndexByte(section[i+1:], ']')
			if end < 0 {
				return false
			}
			switch section[i+1 : i+1+end] {
			case "h", "hh":
				tokens = append(tokens, 'h')
			case "m", "mm", "s", "ss":
				tokens = append(tokens, 's')
			}
			i += end + 1
		case strings.HasPrefix(section[i:], "am/pm"):
			i += 4
		case strings.HasPrefix(section[i:], "a/p"):
			i += 2
		case strings.HasPrefix(section[i:], "general"):
			i += 6
		case c == 'd' || c == 'y' || strings.HasPrefix(section[i:], "aaa") || strings.HasPrefix(section[i:], "gg"):
			return true
		case c == 'e' && (i+1 == len(section) || section[i+1] != '+' && section[i+1] != '-'):
			return true
		case c == 'h' || c == 's' || c == 'm':
			n := i
			for i+1 < len(section) && section[i+1] == c {
				i++
			}
			if c == 'm' && i-n >= 2 {
				return true
			}
			tokens = append(tokens, c)
		}
	}
	for i, c := range tokens {
		if c == 'm' && (i == 0 || tokens[i-1] != 'h') && (i+1 == len(tokens) || tokens[i+1] != 's') {
			return true
		}
	}
	return false
}
