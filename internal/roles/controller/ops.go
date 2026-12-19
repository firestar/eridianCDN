package controller

import (
	"log/slog"

	apiv1 "meridian/api/v1"
	"meridian/internal/config"
	"meridian/internal/control"
	"meridian/internal/ops"
	"meridian/internal/telemetry"
)

// OpsLinks lists every directional node link's current health for
// automation rules (card 37), page by page.
func OpsLinks(tel *telemetry.Service) func() ([]apiv1.LinkHealth, error) {
	return func() ([]apiv1.LinkHealth, error) {
		var out []apiv1.LinkHealth
		after := ""
		for {
			page, err := tel.Links(telemetry.LinkQuery{}, after, telemetry.MaxPageLimit)
			if err != nil {
				return out, err
			}
			out = append(out, page.Items...)
			if page.NextCursor == "" {
				return out, nil
			}
			after = page.NextCursor
		}
	}
}

// OpsOptions wires operations, automation and alerts (card 37) to the
// control stream (node health and actions), telemetry (link health) and
// controller.smtp (email).
func OpsOptions(cfg *config.Config, ctl *control.Service, tel *telemetry.Service, log *slog.Logger) ops.Options {
	return ops.Options{Logger: log.With("component", "ops"), Control: ctl, Links: OpsLinks(tel),
		SMTP: cfg.Controller.SMTP, ConsoleURL: cfg.Controller.PublicURL, Changed: ctl.Notify}
}
