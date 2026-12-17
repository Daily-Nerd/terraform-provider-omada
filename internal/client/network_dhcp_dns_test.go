package client

import (
	"encoding/json"
	"testing"
)

// The controller web UI builds dhcpSettings with the keys dhcpns, priDns and
// sndDns. These tests pin the secondary DNS wire name to that contract.

func TestInterfaceDHCPSettings_SecondaryDNSWireName(t *testing.T) {
	body, err := json.Marshal(InterfaceDHCPSettings{
		Dhcpns:       "manual",
		PriDns:       "1.1.1.1",
		SecondaryDns: "9.9.9.9",
	})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	if m["priDns"] != "1.1.1.1" {
		t.Errorf("priDns = %v, want 1.1.1.1", m["priDns"])
	}
	if m["sndDns"] != "9.9.9.9" {
		t.Errorf("sndDns = %v, want 9.9.9.9 (body: %s)", m["sndDns"], body)
	}
	if _, ok := m["secondaryDns"]; ok {
		t.Errorf("unexpected secondaryDns key in body: %s", body)
	}
}

func TestDHCPSettings_SecondaryDNSWireName(t *testing.T) {
	body, err := json.Marshal(DHCPSettings{Dhcpns: "manual", PriDns: "1.1.1.1", SecondaryDns: "9.9.9.9"})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	if m["sndDns"] != "9.9.9.9" {
		t.Errorf("sndDns = %v, want 9.9.9.9 (body: %s)", m["sndDns"], body)
	}
}

func TestDHCPSettings_ReadsSecondaryDNSFromSndDns(t *testing.T) {
	var d DHCPSettings
	in := `{"enable":true,"dhcpns":"manual","priDns":"1.1.1.1","sndDns":"9.9.9.9"}`
	if err := json.Unmarshal([]byte(in), &d); err != nil {
		t.Fatal(err)
	}
	if d.SecondaryDns != "9.9.9.9" {
		t.Errorf("SecondaryDns = %q, want 9.9.9.9", d.SecondaryDns)
	}
}
