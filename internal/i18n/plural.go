package i18n

// cardinalCategory implements the CLDR cardinal rules for integer counts in
// the supported catalogs. Chinese, Japanese and Korean only use "other".
// https://www.unicode.org/reports/tr35/tr35-numbers.html#Language_Plural_Rules
func cardinalCategory(locale Locale, value any) string {
	var count uint64
	switch n := value.(type) {
	case int:
		if n < 0 {
			return "other"
		}
		count = uint64(n)
	case int8:
		if n < 0 {
			return "other"
		}
		count = uint64(n)
	case int16:
		if n < 0 {
			return "other"
		}
		count = uint64(n)
	case int32:
		if n < 0 {
			return "other"
		}
		count = uint64(n)
	case int64:
		if n < 0 {
			return "other"
		}
		count = uint64(n)
	case uint:
		count = uint64(n)
	case uint8:
		count = uint64(n)
	case uint16:
		count = uint64(n)
	case uint32:
		count = uint64(n)
	case uint64:
		count = n
	default:
		return "other"
	}
	switch locale {
	case "en":
		if count == 1 {
			return "one"
		}
	case "ru":
		lastDigit, lastTwoDigits := count%10, count%100
		if lastTwoDigits < 11 || lastTwoDigits > 14 {
			switch lastDigit {
			case 1:
				return "one"
			case 2, 3, 4:
				return "few"
			}
		}
		return "many"
	}
	return "other"
}
