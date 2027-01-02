package systemlogic

import (
	"strings"

	"github.com/myelophone/goserver/web/runtime"
)

type ViewAnnouncementBarData struct{ runtime.Noop }

func (ViewAnnouncementBarData) Render(_ *runtime.Context, props runtime.Props) (runtime.Data, error) {
	title := strings.TrimSpace(props.String("title"))
	return runtime.Data{
		"announcementTitle":       title,
		"announcementDescription": strings.TrimSpace(props.String("description")),
		"announcementIcon":        strings.TrimSpace(props.String("icon")),
		"announcementHasTitle":    title != "",
		"announcementColor":       buttonOption(props.String("color"), "primary", "gray", "primary", "info", "success", "warning", "error"),
		"announcementVariant":     buttonOption(props.String("variant"), "soft", "solid", "soft", "outline"),
		"announcementSticky":      props.Bool("sticky"),
		"announcementClosable":    props.Bool("closable"),
		"announcementCloseLabel":  defaultString(strings.TrimSpace(props.String("closeLabel")), "Close announcement"),
	}, nil
}
