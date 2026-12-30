package workbook

import (
	"fmt"
	"math"

	"excellens/internal/styles"
)

// MS-XLS DXFN uses separate presence and ignore bits. The bytes of ignored
// fields can be arbitrary, including those in the fixed-size font block.
func (w *Workbook) biffCFStyle(data []byte, extended bool) *DifferentialStyle {
	if len(data) == 0 {
		return nil
	}
	s := new(DifferentialStyle)
	f := xlsbFields{data: data} // bounded little-endian primitives shared with BIFF12
	flags, options := f.u32(), f.u16()
	palette := w.source.xlsPalette
	if flags&(1<<25) != 0 {
		if options&1 == 0 {
			f.u8()
			id := int(f.u8())
			if flags&(1<<19) == 0 {
				s.NumberFormat = &DifferentialNumberFormat{ID: id, Code: w.NumFmts[id]}
			}
		} else {
			n := int(f.u16())
			v := f.take(n - 2)
			code, used, err := xlsInlineUnicode(v, false)
			if err != nil || used != len(v) || code == "" {
				s.Notice = "BIFF8 条件数字格式无效"
			} else if flags&(1<<19) == 0 {
				s.NumberFormat = &DifferentialNumberFormat{ID: 164, Code: code}
			}
		}
	}
	if flags&(1<<26) != 0 {
		if v := f.take(118); v != nil {
			biffCFFont(s, v, palette)
		}
	}
	if flags&(1<<27) != 0 {
		a := f.u32()
		f.u32()
		if flags&1 == 0 {
			s.Horizontal = new(xlsbHorizontal[a&7])
		}
		if flags&2 == 0 {
			v := a >> 4 & 7
			if int(v) >= len(xlsbVertical) {
				s.Notice = "BIFF8 条件对齐方式无效"
			} else {
				s.Vertical = new(xlsbVertical[v])
			}
		}
		if flags&4 == 0 {
			s.Wrap = new(a&8 != 0)
		}
		if flags&8 == 0 {
			s.Notice = "BIFF8 条件文字旋转尚未还原"
		}
	}
	if flags&(1<<28) != 0 {
		s.Border = &DifferentialBorders{}
		first, second := f.u32(), f.u32()
		colors := [4]uint32{first >> 16, first >> 23, second, second >> 7}
		for i, dst := range []**DifferentialBorderSide{&s.Border.Left, &s.Border.Right, &s.Border.Top, &s.Border.Bottom} {
			if flags&(1<<(10+i)) != 0 {
				continue
			}
			kind := int(first >> (4 * i) & 15)
			if kind >= len(xlsbBorders) {
				s.Notice = "BIFF8 条件边框无效"
				continue
			}
			color := biffPaletteColor(uint16(colors[i]&127), palette)
			*dst = &DifferentialBorderSide{Style: new(xlsbBorders[kind]), Color: &color, AutoColor: color == ""}
		}
		if options&4 != 0 || flags&(3<<14) != 3<<14 {
			s.Notice = "BIFF8 条件外框或斜线尚未还原"
		}
	}
	if flags&(1<<29) != 0 {
		pattern, colors := f.u16()>>10, f.u16()
		switch {
		case flags&(1<<16) == 0 && pattern > 1:
			s.Notice = "BIFF8 条件图案填充尚未还原"
		case flags&(1<<16) == 0 && pattern == 0:
			s.Background = new("")
		case flags&(1<<16) == 0 && pattern == 1 && flags&(1<<17) == 0:
			s.Background = new(biffPaletteColor(colors&127, palette))
		case flags&(1<<18) == 0:
			s.Background = new(biffPaletteColor(colors>>7&127, palette))
		case flags&(1<<17) == 0:
			s.Background = new(biffPaletteColor(colors&127, palette))
		}
	}
	if flags&(1<<30) != 0 {
		f.take(2)
	}
	if extended && len(f.data) > 0 && f.err == nil {
		f.take(6)
		n := int(f.u16())
		for i := 0; i < n && f.err == nil; i++ {
			prop, size := f.u16(), int(f.u16())
			v := f.take(size - 4)
			if len(v) != 16 {
				s.Notice = "BIFF8 条件样式扩展未完整还原"
				continue
			}
			tint := int16(xlsUint16(v, 2))
			color := w.biffCFColor(uint32(xlsUint16(v, 0)), v[4:8], float64(tint)/32767)
			if color == "" {
				s.Notice = "BIFF8 条件样式颜色未完整还原"
				continue
			}
			switch prop {
			case 4, 5:
				s.Background = &color
			case 13:
				s.Font.Color = color
				s.Font.AutoColor = false
			case 7, 8, 9, 10:
				if s.Border != nil {
					side := []*DifferentialBorderSide{s.Border.Top, s.Border.Bottom, s.Border.Left, s.Border.Right}[prop-7]
					if side != nil {
						side.Color = &color
						side.AutoColor = false
						continue
					}
				}
				s.Notice = "BIFF8 条件边框颜色没有对应边框"
			default:
				s.Notice = "BIFF8 条件样式扩展未完整还原"
			}
		}
	}
	if f.err != nil || len(f.data) != 0 {
		s.Notice = "BIFF8 条件样式字段不完整"
	}
	return s
}

func biffCFFont(s *DifferentialStyle, v []byte, palette map[uint16]string) {
	if v[0] != 0 {
		name, n, err := biffCatalogueString(v[1:64], int(v[0]))
		if err != nil || n > 63 {
			s.Notice = "BIFF8 条件字体名称无效"
		} else {
			s.Font.Name = name
		}
	}
	if size := int32(xlsUint32(v, 64)); size > 0 && size <= 8190 {
		s.Font.Size = float64(size) / 20
	}
	attr, ignore := xlsUint32(v, 68), xlsUint32(v, 88)
	if ignore&2 == 0 {
		s.Font.Italic = new(attr&2 != 0)
	}
	if ignore&8 == 0 {
		s.Font.Strike = new(attr&8 != 0)
	}
	if xlsUint32(v, 100) == 0 {
		s.Font.Bold = new(xlsUint16(v, 72) >= 600)
	}
	if xlsUint32(v, 96) == 0 {
		s.Font.Underline = map[byte]string{0: "none", 1: "single", 2: "double", 33: "singleAccounting", 34: "doubleAccounting"}[v[76]]
		if s.Font.Underline == "" {
			s.Notice = "BIFF8 条件下划线无效"
		}
	}
	if xlsUint32(v, 92) == 0 {
		s.Font.Vertical = map[uint16]string{0: "baseline", 1: "superscript", 2: "subscript"}[xlsUint16(v, 74)]
	}
	switch index := xlsUint32(v, 80); index {
	case 0xffffffff:
	case 32767, 64:
		s.Font.AutoColor = true
	default:
		if index < 64 {
			s.Font.Color = biffPaletteColor(uint16(index), palette)
		} else {
			s.Notice = "BIFF8 条件字体颜色无效"
		}
	}
}

func (w *Workbook) biffCFColor(kind uint32, v []byte, tint float64) string {
	if len(v) != 4 || tint < -1 || tint > 1 || math.IsNaN(tint) {
		return ""
	}
	var color string
	switch kind {
	case 1:
		color = biffPaletteColor(xlsUint16(v, 0), w.source.xlsPalette)
	case 2:
		color = fmt.Sprintf("#%02X%02X%02X", v[0], v[1], v[2])
	case 3:
		index := xlsUint32(v, 0)
		if index < uint32(len(w.ThemeColors)) {
			color = w.ThemeColors[index]
		}
	}
	if color != "" && tint != 0 {
		return styles.TintHex(color, tint)
	}
	return color
}
