// Command machine-monitoring-dashboard shows which machines run, stand idle or
// are stopped, from their own signals.
package main

import (
	"context"
	"log"

	"zenvosoft.com/machine-monitoring-dashboard/internal/domain"
	"zenvosoft.com/machine-monitoring-dashboard/internal/handlers"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/auth"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/web"
	"zenvosoft.com/machine-monitoring-dashboard/ui"
)

func main() {
	app, err := web.New(web.Config{
		Name:    "Machine Monitoring Dashboard",
		Tagline: "See running, idle and stopped machines live",
		Accent:  "#1d4ed8",
		Port:    8013,
		RoleNames: map[string]string{
			auth.Viewer:     "Viewer",
			auth.Operator:   "Operator",
			auth.Supervisor: "Production engineer",
		},
		Nav: []web.NavItem{
			{Label: "Live board", Path: "/dashboard", Role: auth.Viewer},
			{Label: "Wall view", Path: "/wall", Role: auth.Viewer},
			{Label: "Day chart", Path: "/day", Role: auth.Viewer},
			{Label: "State log", Path: "/log", Role: auth.Viewer},
			{Label: "Utilisation report", Path: "/reports", Role: auth.Viewer},
			{Label: "Machines", Path: "/machines", Role: auth.Viewer},
			{Label: "Working hours and rules", Path: "/settings", Role: auth.Supervisor},
		},
		Templates: ui.Templates,
		Static:    ui.Static,
	})
	if err != nil {
		log.Fatal(err)
	}
	svc := domain.New(app.DB, app.Audit)
	handlers.Register(app, svc)
	app.OnStart(func(ctx context.Context) error {
		svc.Start(ctx, app.Log)
		return nil
	})
	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
