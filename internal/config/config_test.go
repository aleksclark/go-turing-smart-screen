package config

import (
	"encoding/json"
	"testing"
)

func TestExistingKeysStillParse(t *testing.T) {
	var cfg Config
	if err := json.Unmarshal([]byte(`{"signoz_url":"http://x","signoz_api_key":"k"}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.SignozURL != "http://x" || cfg.SignozAPIKey != "k" {
		t.Fatalf("got %+v", cfg)
	}
	if len(cfg.FleetHosts) != 0 {
		t.Fatalf("fleet_hosts should be optional, got %v", cfg.FleetHosts)
	}
}

func TestFleetHostsOptional(t *testing.T) {
	var cfg Config
	if err := json.Unmarshal([]byte(`{"signoz_url":"http://x","signoz_api_key":"k","fleet_hosts":["node-1","node-2"]}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.FleetHosts) != 2 || cfg.FleetHosts[0] != "node-1" {
		t.Fatalf("got %v", cfg.FleetHosts)
	}
}
