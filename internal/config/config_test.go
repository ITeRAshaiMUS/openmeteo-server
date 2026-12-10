package config

import "testing"

func TestServicePorts(t *testing.T) {
	cases := []struct {
		name                         string
		mode, port, collector, alert string
		wantPort, wantColl, wantAlrt string
	}{
		{"all defaults", "", "", "", "", "4000", "8091", "8092"},
		{"all keeps PORT for the API", "all", "5000", "", "", "5000", "8091", "8092"},
		{"backend keeps PORT for the API", "backend", "5000", "", "", "5000", "8091", "8092"},
		{"collector falls back to PORT", "collector", "9000", "", "", "9000", "9000", "8092"},
		{"collector without PORT", "collector", "", "", "", "4000", "8091", "8092"},
		{"COLLECTOR_PORT wins over PORT", "collector", "9000", "7001", "", "9000", "7001", "8092"},
		{"alerts falls back to PORT", "alerts", "9000", "", "", "9000", "8091", "9000"},
		{"ALERTS_PORT wins over PORT", "ALERTS", "9000", "", "7002", "9000", "8091", "7002"},
		{"alerts without PORT", "alerts", "", "", "", "4000", "8091", "8092"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// An empty value counts as unset (see str).
			t.Setenv("MODE", c.mode)
			t.Setenv("PORT", c.port)
			t.Setenv("COLLECTOR_PORT", c.collector)
			t.Setenv("ALERTS_PORT", c.alert)
			cfg := Load()
			if cfg.Port != c.wantPort || cfg.CollectorPort != c.wantColl || cfg.AlertsPort != c.wantAlrt {
				t.Errorf("Port/CollectorPort/AlertsPort = %s/%s/%s, want %s/%s/%s",
					cfg.Port, cfg.CollectorPort, cfg.AlertsPort, c.wantPort, c.wantColl, c.wantAlrt)
			}
		})
	}
}
