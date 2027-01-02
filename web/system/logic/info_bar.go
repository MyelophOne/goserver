package systemlogic

import (
	"fmt"
	"strings"

	"github.com/myelophone/goserver/web/runtime"
)

type ViewInfoBarData struct{ runtime.Noop }
type ViewInfoBarItemData struct{ runtime.Noop }
type ViewInfoBarActionData struct{ runtime.Noop }

func (ViewInfoBarData) Render(_ *runtime.Context, props runtime.Props) (runtime.Data, error) {
	iconSize := normalizeIconSize(strings.TrimSpace(props.String("iconSize")))
	if iconSize == "" {
		iconSize = "1rem"
	}
	return runtime.Data{"infoBarClasses": strings.TrimSpace(strings.Join([]string{props.String("class"), props.String("wrapperClass")}, " ")), "infoBarIconSize": iconSize, "infoBarLabel": defaultString(strings.TrimSpace(props.String("ariaLabel")), "Information bar")}, nil
}

func (ViewInfoBarItemData) Render(_ *runtime.Context, props runtime.Props) (runtime.Data, error) {
	label, exists := props["label"]
	return runtime.Data{
		"infoBarItemIcon":        strings.TrimSpace(props.String("icon")),
		"infoBarItemLabel":       strings.TrimSpace(fmt.Sprint(label)),
		"infoBarItemHasLabel":    exists && label != nil,
		"infoBarItemIconClass":   strings.TrimSpace(props.String("iconClass")),
		"infoBarItemTextClass":   strings.TrimSpace(props.String("textClass")),
		"infoBarItemInteractive": props.Bool("interactive"),
	}, nil
}

func (ViewInfoBarActionData) Render(_ *runtime.Context, props runtime.Props) (runtime.Data, error) {
	label := strings.TrimSpace(props.String("label"))
	return runtime.Data{"infoBarActionIcon": strings.TrimSpace(props.String("icon")), "infoBarActionLabel": label, "infoBarActionIconClass": strings.TrimSpace(props.String("iconClass")), "infoBarActionTitle": defaultString(label, "Action")}, nil
}
