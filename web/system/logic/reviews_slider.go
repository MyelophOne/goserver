package systemlogic

import (
	"strings"

	"github.com/myelophone/goserver/web/runtime"
)

type ViewReviewsSliderData struct{ runtime.Noop }
type ViewReviewSlideData struct{ runtime.Noop }

func (ViewReviewsSliderData) Render(_ *runtime.Context, props runtime.Props) (runtime.Data, error) {
	interval := props.Int("autoScrollInterval")
	if interval < 1000 || interval > 60000 {
		interval = 4000
	}
	return runtime.Data{"reviewsAutoScroll": defaultBool(props, "autoScroll", true), "reviewsInterval": interval, "reviewsLabel": defaultString(strings.TrimSpace(props.String("ariaLabel")), "Customer reviews")}, nil
}

func (ViewReviewSlideData) Render(_ *runtime.Context, props runtime.Props) (runtime.Data, error) {
	name, city, avatar, link := strings.TrimSpace(props.String("name")), strings.TrimSpace(props.String("city")), strings.TrimSpace(props.String("avatar")), strings.TrimSpace(props.String("link"))
	return runtime.Data{
		"reviewText":        strings.TrimSpace(props.String("text")),
		"reviewName":        name,
		"reviewCity":        city,
		"reviewAvatar":      avatar,
		"reviewLink":        link,
		"reviewLinkLabel":   defaultString(strings.TrimSpace(props.String("linkLabel")), "Подробнее"),
		"reviewHasFooter":   name != "" || link != "" || avatar != "",
		"reviewHasName":     name != "",
		"reviewHasCity":     city != "",
		"reviewHasAvatar":   avatar != "",
		"reviewHasIdentity": name != "" || city != "",
		"reviewHasLink":     link != "",
	}, nil
}
