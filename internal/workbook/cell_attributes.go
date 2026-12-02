package workbook

import "bytes"

// readCellStart obtains both the end and the three borrowed attributes in one
// scan of ordinary Excel start tags. Unusual attribute order, lengthy values,
// quoting and chunk boundaries retain the general tokenizer's behavior.
func readCellStart(data []byte, start int) (end int, ref, typ, style []byte) {
	tag := data[start:]
	if len(tag) >= 8 && bytes.HasPrefix(tag, []byte(`<c r="`)) {
		at := 6
		if quote := bytes.IndexByte(tag[at:min(len(tag), at+16)], '"'); quote >= 0 {
			ref = tag[at : at+quote]
			at += quote + 1
			for at < len(tag) {
				if tag[at] == '>' {
					return start + at, ref, typ, style
				}
				if tag[at] == '/' && at+1 < len(tag) && tag[at+1] == '>' {
					return start + at + 1, ref, typ, style
				}
				if at+4 >= len(tag) || tag[at] != ' ' || tag[at+2] != '=' || tag[at+3] != '"' {
					break
				}
				key := tag[at+1]
				if (key != 's' || style != nil) && (key != 't' || typ != nil) {
					break
				}
				at += 4
				quote := bytes.IndexByte(tag[at:min(len(tag), at+16)], '"')
				if quote < 0 {
					break
				}
				if key == 's' {
					style = tag[at : at+quote]
				} else {
					typ = tag[at : at+quote]
				}
				at += quote + 1
			}
		}
	}
	end = fastTagEnd(data, start)
	if end < 0 {
		return -1, nil, nil, nil
	}
	ref, typ, style = xmlCellAttributes(data[start : end+1])
	return
}

// xmlCellAttributes reads the three hot-path attributes in one pass. The
// generic xmlAttribute helper remains the reference for row/formula tags.
// This function operates on the exact <c ...> start tag, whose attribute
// values have already been bounded by fastTagEnd, and returns borrowed slices.
func xmlCellAttributes(tag []byte) (ref, typ, style []byte) {
	i := 1
	for i < len(tag) && !isXMLSpace(tag[i]) && tag[i] != '>' && tag[i] != '/' {
		i++
	}
	for i < len(tag) {
		for i < len(tag) && (isXMLSpace(tag[i]) || tag[i] == '/') {
			i++
		}
		if i >= len(tag) || tag[i] == '>' || tag[i] == '?' {
			break
		}
		start := i
		for i < len(tag) && !isXMLSpace(tag[i]) && tag[i] != '=' && tag[i] != '/' && tag[i] != '>' {
			i++
		}
		name := tag[start:i]
		for i < len(tag) && isXMLSpace(tag[i]) {
			i++
		}
		if i >= len(tag) || tag[i] != '=' {
			continue
		}
		i++
		for i < len(tag) && isXMLSpace(tag[i]) {
			i++
		}
		if i >= len(tag) {
			break
		}
		quote := tag[i]
		if quote != '\'' && quote != '"' {
			continue
		}
		i++
		valueStart := i
		for i < len(tag) && tag[i] != quote {
			i++
		}
		value := tag[valueStart:i]
		if i < len(tag) {
			i++
		}
		if len(name) == 1 {
			switch name[0] {
			case 'r':
				if ref == nil {
					ref = value
				}
			case 't':
				if typ == nil {
					typ = value
				}
			case 's':
				if style == nil {
					style = value
				}
			}
		}
	}
	return
}
