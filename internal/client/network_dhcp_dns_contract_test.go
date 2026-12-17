package client

import (
	"encoding/json"
	"os"
	"testing"
)

// loadConfirmDHCPFixture returns lanNetwork.dhcpSettings from the request the
// controller UI sends on PUT .../networks/{id}/confirm.
func loadConfirmDHCPFixture(t *testing.T) json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile("testdata/network_confirm_dhcp_manual_dns.json")
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		LanNetwork struct {
			DHCPSettings json.RawMessage `json:"dhcpSettings"`
		} `json:"lanNetwork"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	return env.LanNetwork.DHCPSettings
}

func TestInterfaceDHCPSettings_MatchesCapturedConfirmDNSKeys(t *testing.T) {
	var want map[string]any
	if err := json.Unmarshal(loadConfirmDHCPFixture(t), &want); err != nil {
		t.Fatal(err)
	}

	body, err := json.Marshal(InterfaceDHCPSettings{
		Enable:       true,
		Dhcpns:       "manual",
		PriDns:       "1.1.1.1",
		SecondaryDns: "9.9.9.9",
	})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}

	for _, k := range []string{"dhcpns", "priDns", "sndDns"} {
		if got[k] != want[k] {
			t.Errorf("key %q = %v, captured controller request has %v (body: %s)", k, got[k], want[k], body)
		}
	}
	if _, ok := got["secondaryDns"]; ok {
		t.Errorf("unexpected secondaryDns key (body: %s)", body)
	}
}

func TestDHCPSettings_DecodesCapturedConfirmFixture(t *testing.T) {
	var d DHCPSettings
	if err := json.Unmarshal(loadConfirmDHCPFixture(t), &d); err != nil {
		t.Fatal(err)
	}
	if d.Dhcpns != "manual" || d.PriDns != "1.1.1.1" || d.SecondaryDns != "9.9.9.9" {
		t.Errorf("decoded %+v, want manual / 1.1.1.1 / 9.9.9.9", d)
	}
}
