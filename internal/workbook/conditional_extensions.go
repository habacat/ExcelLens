package workbook

import (
	"context"
	"encoding/xml"
	"errors"
	"slices"
	"strings"

	"excellens/internal/formats"
)

const (
	cfX14                   = "http://schemas.microsoft.com/office/spreadsheetml/2009/9/main"
	cfXM                    = "http://schemas.microsoft.com/office/excel/2006/main"
	conditionalExtensionURI = "{78C0D931-6437-407D-A8EE-F0AAD7539E65}"
	conditionalLinkURI      = "{B025F937-C7B1-47D3-B67F-A62EFF666E3E}"
)

// Each callback must consume exactly one child. Never search descendants by
// local name: a foreign extension must not be interpreted as a trusted rule.
func conditionalChildren(d *xml.Decoder, start xml.StartElement, child func(xml.StartElement) error) error {
	for {
		token, err := d.Token()
		if err != nil {
			return err
		}
		switch t := token.(type) {
		case xml.StartElement:
			if err := child(t); err != nil {
				return err
			}
		case xml.EndElement:
			if t.Name == start.Name {
				return nil
			}
		}
	}
}

func conditionalAttr(start xml.StartElement, name string) string {
	for _, a := range start.Attr {
		if a.Name.Space == "" && a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func readConditionalLink(d *xml.Decoder, start xml.StartElement) (string, error) {
	var id string
	valid := true
	err := conditionalChildren(d, start, func(ext xml.StartElement) error {
		if ext.Name != (xml.Name{Space: start.Name.Space, Local: "ext"}) || !strings.EqualFold(conditionalAttr(ext, "uri"), conditionalLinkURI) {
			valid = false
			return d.Skip()
		}
		return conditionalChildren(d, ext, func(node xml.StartElement) error {
			if node.Name != (xml.Name{Space: cfX14, Local: "id"}) || id != "" {
				valid = false
				return d.Skip()
			}
			text, complete, err := readConditionalFormula(d, node)
			if !complete {
				valid = false
			}
			id = strings.ToUpper(strings.TrimSpace(text))
			return err
		})
	})
	if !valid {
		id = ""
	}
	return id, err
}

type conditionalExtensionGroup struct {
	ranges []CellMerge
	rules  []SourceConditionalRule
	notice string
}

type conditionalExtensions struct {
	groups        []conditionalExtensionGroup
	rules, ranges int
}

func (x *conditionalExtensions) read(ctx context.Context, w *Workbook, d *xml.Decoder, start xml.StartElement) error {
	if !strings.EqualFold(conditionalAttr(start, "uri"), conditionalExtensionURI) {
		return errors.New("条件格式扩展标识无效")
	}
	return conditionalChildren(d, start, func(list xml.StartElement) error {
		if list.Name != (xml.Name{Space: cfX14, Local: "conditionalFormattings"}) {
			return errors.New("条件格式扩展命名空间或结构无效")
		}
		return conditionalChildren(d, list, func(group xml.StartElement) error {
			if group.Name != (xml.Name{Space: cfX14, Local: "conditionalFormatting"}) || len(x.groups) >= formats.ConditionalBlocks {
				return errors.New("条件格式扩展组无效或超限")
			}
			var g conditionalExtensionGroup
			for _, a := range group.Attr {
				if a.Name.Space == "xmlns" || a.Name.Local == "xmlns" {
					continue
				}
				if a.Name.Space != "" || a.Name.Local != "pivot" || a.Value != "0" && a.Value != "false" {
					g.notice = "扩展条件格式适用对象尚未支持"
				}
			}
			err := conditionalChildren(d, group, func(node xml.StartElement) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				switch node.Name {
				case xml.Name{Space: cfX14, Local: "cfRule"}:
					if x.rules >= formats.ConditionalRules {
						return errors.New("扩展条件格式规则超过读取容量")
					}
					rule, err := w.readSourceConditionalRule(d, node)
					if err != nil {
						return err
					}
					g.rules = append(g.rules, rule)
					x.rules++
				case xml.Name{Space: cfXM, Local: "sqref"}:
					if len(g.ranges) != 0 {
						return errors.New("扩展条件格式适用范围重复")
					}
					var raw string
					if err := d.DecodeElement(&raw, &node); err != nil {
						return err
					}
					ranges, err := parseConditionalRanges(raw)
					if err != nil {
						return err
					}
					x.ranges += len(ranges)
					if x.ranges > formats.ConditionalRanges {
						return errors.New("扩展条件格式适用范围总数超限")
					}
					g.ranges = ranges
				default:
					g.notice = "扩展条件格式含未知子项"
					return d.Skip()
				}
				return nil
			})
			if err != nil {
				return err
			}
			if len(g.ranges) == 0 {
				return errors.New("扩展条件格式缺少可靠适用范围")
			}
			x.groups = append(x.groups, g)
			return nil
		})
	})
}

func (x *conditionalExtensions) bind(w *Workbook, index *SourceConditionalFormats, entries *[]conditionalRangeEntry) error {
	owners := make(map[string]int)
	for i := range index.rules {
		r := &index.rules[i]
		if id := r.source.extensionID; id != "" {
			if previous, ok := owners[id]; ok {
				if previous >= 0 {
					index.rules[previous].predicateNotice = "条件格式扩展编号重复"
				}
				r.predicateNotice = "条件格式扩展编号重复"
				owners[id] = -1
			} else {
				owners[id] = i
			}
		}
	}
	seen := make(map[string]bool)
	for _, g := range x.groups {
		groupID := len(index.groups)
		group := conditionalGroup{ranges: g.ranges, anchorRow: g.ranges[0].Row, anchorCol: g.ranges[0].Col, notice: g.notice}
		before := len(index.rules)
		for _, s := range g.rules {
			id := s.extensionID
			if owner, ok := owners[id]; ok {
				if owner < 0 {
					continue
				}
				r := &index.rules[owner]
				if seen[id] || s.Type != r.source.Type || !slices.Equal(g.ranges, index.groups[r.group].ranges) || s.Priority != 0 && s.Priority != r.source.Priority || g.notice != "" || s.Notice != "" || s.graphic == nil || r.source.graphic == nil {
					r.predicateNotice = "条件格式扩展与原规则不一致"
				} else {
					base := r.source
					base.graphic = mergeConditionalGraphic(base.graphic, s.graphic)
					*r = w.compileSourceConditionalRule(base, r.group, index.sheetName)
				}
				seen[id] = true
				continue
			}
			if s.Priority == 0 {
				group.notice = "扩展条件格式缺少可绑定的原规则"
				continue
			}
			if len(index.rules) >= formats.ConditionalRules {
				return errors.New("条件格式规则数量超限")
			}
			index.rules = append(index.rules, w.compileSourceConditionalRule(s, groupID, index.sheetName))
		}
		if before == len(index.rules) && group.notice == "" && len(g.rules) > 0 {
			continue
		}
		if len(g.rules) == 0 {
			group.notice = "扩展条件格式没有可读取的规则"
		}
		if len(index.groups) >= formats.ConditionalBlocks || len(*entries)+len(group.ranges) > formats.ConditionalRanges {
			return errors.New("条件格式适用范围总数超限")
		}
		for _, area := range group.ranges {
			*entries = append(*entries, conditionalRangeEntry{area: area, group: groupID})
		}
		index.groups = append(index.groups, group)
	}
	for id, i := range owners {
		if i >= 0 && !seen[id] {
			index.rules[i].predicateNotice = "条件格式扩展缺失，无法完整还原"
		}
	}
	return nil
}
