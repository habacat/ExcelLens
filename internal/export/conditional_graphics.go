package export

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"excellens/internal/workbook"
)

//go:embed conditional-icons.generated.json
var conditionalIconJSON string

var conditionalIconSources = func() map[string]string {
	var images map[string]string
	if err := json.Unmarshal([]byte(conditionalIconJSON), &images); err != nil {
		panic(err)
	}
	return images
}()

func graphicColor(s string) bool {
	if len(s) != 7 || s[0] != '#' {
		return false
	}
	_, err := strconv.ParseUint(s[1:], 16, 24)
	return err == nil
}

func conditionalHTMLGraphic(p *workbook.ConditionalPresentation) (string, string) {
	css := "position:relative;isolation:isolate;min-width:52px;height:18px;print-color-adjust:exact;"
	var b strings.Builder
	if bar := p.Bar; bar != nil && graphicColor(bar.Color) {
		fill := bar.Color
		if bar.Gradient {
			dir := "right"
			if bar.End < bar.Start {
				dir = "left"
			}
			fill = "linear-gradient(to " + dir + "," + fill + "," + fill + "18)"
		}
		border := ""
		if graphicColor(bar.Border) {
			border = "border:1px solid " + bar.Border + ";"
		}
		if bar.End != bar.Start {
			fmt.Fprintf(&b, `<span aria-hidden="true" style="position:absolute;inset-block:1px;z-index:-1;box-sizing:border-box;left:%.8g%%;width:%.8g%%;background:%s;%s"></span>`, min(bar.Start, bar.End)*100, math.Abs(bar.End-bar.Start)*100, fill, border)
		}
		if graphicColor(bar.AxisColor) {
			fmt.Fprintf(&b, `<span aria-hidden="true" style="position:absolute;inset-block:0;z-index:-1;left:%.8g%%;border-left:1px dashed %s"></span>`, bar.Axis*100, bar.AxisColor)
		}
	}
	if icon := p.Icon; icon != nil {
		if src := conditionalIconSources[icon.Set+"."+strconv.Itoa(icon.Index)]; src != "" {
			css += "padding-left:20px;"
			fmt.Fprintf(&b, `<img alt="%d / %c" width="16" height="16" style="position:absolute;left:2px;top:50%%;transform:translateY(-50%%)" src="%s">`, icon.Index+1, icon.Set[0], src)
		}
	}
	return css, b.String()
}
