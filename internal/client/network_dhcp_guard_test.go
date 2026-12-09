package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
)

func strPtr(s string) *string { return &s }

// networkMock serves a single raw network object on the legacy list endpoint
// and records the body of the last PATCH/POST against it.
type networkMock struct {
	raw       string
	patchBody map[string]any
	postBody  map[string]any
}

func (m *networkMock) handlers(t *testing.T) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"/sites/site-1/setting/lan/networks": func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				_ = json.NewDecoder(r.Body).Decode(&m.postBody)
				_ = json.NewEncoder(w).Encode(APIResponse{Result: mustMarshal(t, "new-id")})
				return
			}
			page := `{"totalRows":1,"currentPage":1,"currentSize":100,"data":[` + m.raw + `]}`
			_ = json.NewEncoder(w).Encode(APIResponse{Result: json.RawMessage(page)})
		},
		"/sites/site-1/setting/lan/networks/net-1": func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&m.patchBody)
			_ = json.NewEncoder(w).Encode(APIResponse{Result: json.RawMessage(`{}`)})
		},
	}
}

func nested(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()
	v, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("key %q missing or not an object in %v", key, m)
	}
	return v
}

// The exact #67 scenario: the controller holds mode and dhcpSvr1 which the
// provider does not manage. A PATCH that only carries enable must not wipe
// them, and unknown top-level / nested keys must survive too.
func TestUpdateNetwork_PreservesUnmodeledFields(t *testing.T) {
	mock := &networkMock{raw: `{"id":"net-1","name":"servers","purpose":"vlan","vlan":70,` +
		`"futureField":42,"someObject":{"keep":"me","other":1},` +
		`"dhcpGuard":{"enable":true,"mode":2,"dhcpSvr1":"10.20.0.1","extraKey":"x"}}`}
	server := mockOmadaServer(t, mock.handlers(t))
	defer server.Close()
	c := newTestClient(t, server)

	// Provider-managed payload: enable only, no servers configured.
	_, err := c.UpdateNetwork(context.Background(), "site-1", "net-1", &Network{
		ID: "net-1", Name: "servers", Purpose: "vlan", Vlan: 70,
		DhcpGuard: &NetworkDhcpGuard{Enable: true},
	})
	if err != nil {
		t.Fatalf("UpdateNetwork: %v", err)
	}

	guard := nested(t, mock.patchBody, "dhcpGuard")
	if guard["mode"] != float64(2) {
		t.Errorf("dhcpGuard.mode = %v, want 2", guard["mode"])
	}
	if guard["dhcpSvr1"] != "10.20.0.1" {
		t.Errorf("dhcpGuard.dhcpSvr1 = %v, want 10.20.0.1", guard["dhcpSvr1"])
	}
	if guard["extraKey"] != "x" {
		t.Errorf("unknown nested key dropped: %v", guard)
	}
	if guard["enable"] != true {
		t.Errorf("dhcpGuard.enable = %v, want true", guard["enable"])
	}
	if mock.patchBody["futureField"] != float64(42) {
		t.Errorf("unknown top-level field dropped: %v", mock.patchBody["futureField"])
	}
	if nested(t, mock.patchBody, "someObject")["keep"] != "me" {
		t.Errorf("unmanaged nested object dropped: %v", mock.patchBody["someObject"])
	}
}

func TestUpdateNetwork_DhcpGuardServers(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		guard     *NetworkDhcpGuard
		wantSvr1  any // nil = key must be absent
		wantSvr2  any
		wantAbsOK bool
	}{
		{
			name:     "configured servers overwrite controller values",
			raw:      `{"id":"net-1","dhcpGuard":{"enable":true,"dhcpSvr1":"1.1.1.1","dhcpSvr2":"2.2.2.2"}}`,
			guard:    &NetworkDhcpGuard{Enable: true, DhcpSvr1: strPtr("10.0.0.1"), DhcpSvr2: strPtr("10.0.0.2")},
			wantSvr1: "10.0.0.1",
			wantSvr2: "10.0.0.2",
		},
		{
			name:     "configured empty secondary is omitted (never sent as empty) so users can clear it",
			raw:      `{"id":"net-1","dhcpGuard":{"enable":true,"dhcpSvr1":"1.1.1.1","dhcpSvr2":"2.2.2.2"}}`,
			guard:    &NetworkDhcpGuard{Enable: true, DhcpSvr1: strPtr("1.1.1.1"), DhcpSvr2: strPtr("")},
			wantSvr1: "1.1.1.1",
			wantSvr2: nil,
		},
		{
			name:     "configured empty primary is omitted when guard disabled",
			raw:      `{"id":"net-1","dhcpGuard":{"enable":true,"dhcpSvr1":"1.1.1.1","dhcpSvr2":"2.2.2.2"}}`,
			guard:    &NetworkDhcpGuard{Enable: false, DhcpSvr1: strPtr("")},
			wantSvr1: nil,
			wantSvr2: "2.2.2.2",
		},
		{
			name:     "unconfigured secondary keeps controller value",
			raw:      `{"id":"net-1","dhcpGuard":{"enable":true,"dhcpSvr1":"1.1.1.1","dhcpSvr2":"2.2.2.2"}}`,
			guard:    &NetworkDhcpGuard{Enable: true, DhcpSvr1: strPtr("1.1.1.1")},
			wantSvr1: "1.1.1.1",
			wantSvr2: "2.2.2.2",
		},
		{
			name:     "enable=false overwrites a true controller value and does not need a server",
			raw:      `{"id":"net-1","dhcpGuard":{"enable":true,"dhcpSvr1":"1.1.1.1"}}`,
			guard:    &NetworkDhcpGuard{Enable: false},
			wantSvr1: "1.1.1.1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &networkMock{raw: tt.raw}
			server := mockOmadaServer(t, mock.handlers(t))
			defer server.Close()
			c := newTestClient(t, server)

			_, err := c.UpdateNetwork(context.Background(), "site-1", "net-1", &Network{ID: "net-1", DhcpGuard: tt.guard})
			if err != nil {
				t.Fatalf("UpdateNetwork: %v", err)
			}
			guard := nested(t, mock.patchBody, "dhcpGuard")
			if guard["dhcpSvr1"] != tt.wantSvr1 {
				t.Errorf("dhcpSvr1 = %v, want %v", guard["dhcpSvr1"], tt.wantSvr1)
			}
			if guard["dhcpSvr2"] != tt.wantSvr2 {
				t.Errorf("dhcpSvr2 = %v, want %v", guard["dhcpSvr2"], tt.wantSvr2)
			}
			if guard["enable"] != tt.guard.Enable {
				t.Errorf("enable = %v, want %v", guard["enable"], tt.guard.Enable)
			}
		})
	}
}

// A managed bool false must overwrite a true on the controller; the raw merge
// must not treat zero values as "unset".
func TestUpdateNetwork_ManagedFalseOverwrites(t *testing.T) {
	mock := &networkMock{raw: `{"id":"net-1","isolation":true,"portal":true}`}
	server := mockOmadaServer(t, mock.handlers(t))
	defer server.Close()
	c := newTestClient(t, server)

	if _, err := c.UpdateNetwork(context.Background(), "site-1", "net-1", &Network{ID: "net-1"}); err != nil {
		t.Fatalf("UpdateNetwork: %v", err)
	}
	if mock.patchBody["isolation"] != false || mock.patchBody["portal"] != false {
		t.Errorf("managed false did not overwrite: isolation=%v portal=%v", mock.patchBody["isolation"], mock.patchBody["portal"])
	}
}

func TestUpdateNetwork_RejectsEnabledGuardWithoutServer(t *testing.T) {
	tests := []struct {
		name  string
		raw   string
		guard *NetworkDhcpGuard
	}{
		{"nothing on controller or plan", `{"id":"net-1","dhcpGuard":{}}`, &NetworkDhcpGuard{Enable: true}},
		{"plan clears the only server", `{"id":"net-1","dhcpGuard":{"enable":true,"dhcpSvr1":"1.1.1.1"}}`, &NetworkDhcpGuard{Enable: true, DhcpSvr1: strPtr("")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &networkMock{raw: tt.raw}
			server := mockOmadaServer(t, mock.handlers(t))
			defer server.Close()
			c := newTestClient(t, server)

			_, err := c.UpdateNetwork(context.Background(), "site-1", "net-1", &Network{ID: "net-1", DhcpGuard: tt.guard})
			if err == nil || !strings.Contains(err.Error(), "dhcp_guard_enable = false") {
				t.Fatalf("want allow-list error, got %v", err)
			}
			if mock.patchBody != nil {
				t.Errorf("PATCH must not be sent, got %v", mock.patchBody)
			}
		})
	}
}

func TestCreateNetwork_DhcpGuardServers(t *testing.T) {
	mock := &networkMock{raw: `{"id":"new-id","name":"other"}`}
	server := mockOmadaServer(t, mock.handlers(t))
	defer server.Close()
	c := newTestClient(t, server)

	_, _ = c.CreateNetwork(context.Background(), "site-1", &Network{
		Name:      "fresh",
		DhcpGuard: &NetworkDhcpGuard{Enable: true, DhcpSvr1: strPtr("10.40.0.1"), DhcpSvr2: strPtr("")},
	})
	guard := nested(t, mock.postBody, "dhcpGuard")
	if guard["dhcpSvr1"] != "10.40.0.1" {
		t.Errorf("create guard = %v", guard)
	}
	if _, ok := guard["dhcpSvr2"]; ok {
		t.Errorf("cleared dhcpSvr2 must be absent on create: %v", guard)
	}
	if _, ok := guard["mode"]; ok {
		t.Errorf("mode must not be invented on create: %v", guard)
	}
}

func TestCreateNetwork_RejectsEnabledGuardWithoutServer(t *testing.T) {
	mock := &networkMock{raw: `{"id":"x","name":"other"}`}
	server := mockOmadaServer(t, mock.handlers(t))
	defer server.Close()
	c := newTestClient(t, server)

	_, err := c.CreateNetwork(context.Background(), "site-1", &Network{
		Name: "fresh", DhcpGuard: &NetworkDhcpGuard{Enable: true},
	})
	if err == nil || !strings.Contains(err.Error(), "dhcp_guard_enable = false") {
		t.Fatalf("want allow-list error, got %v", err)
	}
	if mock.postBody != nil {
		t.Errorf("POST must not be sent")
	}
}

func TestNetworkDhcpGuard_JSON(t *testing.T) {
	var g NetworkDhcpGuard
	if err := json.Unmarshal([]byte(`{"enable":true,"mode":2,"dhcpSvr1":"10.20.0.1"}`), &g); err != nil {
		t.Fatal(err)
	}
	if !g.Enable || g.DhcpSvr1 == nil || *g.DhcpSvr1 != "10.20.0.1" || g.DhcpSvr2 != nil {
		t.Fatalf("decoded = %+v", g)
	}
	out, _ := json.Marshal(g)
	var back map[string]any
	_ = json.Unmarshal(out, &back)
	if back["mode"] != float64(2) {
		t.Errorf("mode lost on round trip: %s", out)
	}
	if _, ok := back["dhcpSvr2"]; ok {
		t.Errorf("absent dhcpSvr2 must not be emitted: %s", out)
	}
}

// The interface (openapi/v1) path sends only enable, dhcpSvr1 and dhcpSvr2.
// The openapi/v1 dhcpGuard shape was never verified live, so unmodeled keys
// (mode, extras) from the controller are deliberately not echoed back.
func TestMergeInterfaceLanNetwork_PreservesDhcpGuard(t *testing.T) {
	var current Network
	if err := json.Unmarshal([]byte(`{"dhcpGuard":{"enable":true,"mode":2,"dhcpSvr1":"10.20.0.1"}}`), &current); err != nil {
		t.Fatal(err)
	}
	plan := &InterfaceLanNetwork{DhcpGuard: NetworkDhcpGuard{Enable: true}}
	merged := mergeInterfaceLanNetwork(&current, plan, "net-1")

	out, _ := json.Marshal(merged)
	var body map[string]any
	_ = json.Unmarshal(out, &body)
	guard := nested(t, body, "dhcpGuard")
	if guard["dhcpSvr1"] != "10.20.0.1" || guard["enable"] != true {
		t.Errorf("interface guard = %v", guard)
	}
	if _, ok := guard["mode"]; ok {
		t.Errorf("interface guard must not carry mode: %v", guard)
	}

	// Configured servers win over the controller's.
	plan = &InterfaceLanNetwork{DhcpGuard: NetworkDhcpGuard{Enable: true, DhcpSvr1: strPtr("10.0.0.9")}}
	merged = mergeInterfaceLanNetwork(&current, plan, "net-1")
	out, _ = json.Marshal(merged)
	_ = json.Unmarshal(out, &body)
	if nested(t, body, "dhcpGuard")["dhcpSvr1"] != "10.0.0.9" {
		t.Errorf("configured server did not win: %s", out)
	}
}

// DhcpGuardSettings is shared by dhcpv6Guard and port_profile
// dhcpL2RelaySettings. Pin its wire format so nobody extends it by accident.
func TestDhcpGuardSettings_WireFormatPinned(t *testing.T) {
	out, _ := json.Marshal(DhcpGuardSettings{Enable: true})
	if string(out) != `{"enable":true}` {
		t.Errorf("DhcpGuardSettings = %s", out)
	}
	out, _ = json.Marshal(InterfaceLanNetwork{DhcpV6Guard: DhcpGuardSettings{Enable: true}})
	if !strings.Contains(string(out), `"dhcpv6Guard":{"enable":true}`) {
		t.Errorf("dhcpv6Guard = %s", out)
	}
	out, _ = json.Marshal(PortProfileV2{DhcpL2RelaySettings: DhcpGuardSettings{Enable: true}})
	if !strings.Contains(string(out), `"dhcpL2RelaySettings":{"enable":true}`) {
		t.Errorf("dhcpL2RelaySettings = %s", out)
	}
	out, _ = json.Marshal(Network{DhcpV6Guard: &DhcpGuardSettings{Enable: true}})
	if !strings.Contains(string(out), `"dhcpv6Guard":{"enable":true}`) {
		t.Errorf("network dhcpv6Guard = %s", out)
	}
}

func TestCheckDhcpGuardAllowList(t *testing.T) {
	tests := []struct {
		name    string
		g       NetworkDhcpGuard
		wantErr bool
	}{
		{"disabled", NetworkDhcpGuard{}, false},
		{"enabled no server", NetworkDhcpGuard{Enable: true}, true},
		{"enabled empty server", NetworkDhcpGuard{Enable: true, DhcpSvr1: strPtr("")}, true},
		{"enabled with server", NetworkDhcpGuard{Enable: true, DhcpSvr1: strPtr("10.0.0.1")}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := checkDhcpGuardAllowList(tt.g); (err != nil) != tt.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// The interface (openapi/v1) path shares MarshalJSON: an explicit clear must
// not fall back to the controller's value and must not be sent as "".
func TestMergeInterfaceLanNetwork_ClearOmitsServer(t *testing.T) {
	var current Network
	if err := json.Unmarshal([]byte(`{"dhcpGuard":{"enable":true,"mode":2,"dhcpSvr1":"10.20.0.1","dhcpSvr2":"10.20.0.2"}}`), &current); err != nil {
		t.Fatal(err)
	}
	plan := &InterfaceLanNetwork{DhcpGuard: NetworkDhcpGuard{Enable: true, DhcpSvr2: strPtr("")}}
	merged := mergeInterfaceLanNetwork(&current, plan, "net-1")
	out, _ := json.Marshal(merged)
	var body map[string]any
	_ = json.Unmarshal(out, &body)
	guard := nested(t, body, "dhcpGuard")
	if _, ok := guard["dhcpSvr2"]; ok {
		t.Errorf("cleared dhcpSvr2 must be absent: %v", guard)
	}
	if guard["dhcpSvr1"] != "10.20.0.1" {
		t.Errorf("unrelated guard keys lost: %v", guard)
	}
	if _, ok := guard["mode"]; ok {
		t.Errorf("interface guard must not carry mode: %v", guard)
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ifaceMock serves the openapi/v1 4-step update sequence plus the legacy GET
// used for the read-merge, recording the dhcpGuard sent on each step.
type ifaceMock struct {
	raw        string
	paramGuard map[string]any
	checkGuard map[string]any
	putGuard   map[string]any
	puts       int
}

func (m *ifaceMock) server(t *testing.T) *httptest.Server {
	t.Helper()
	base := "/openapi/v1/test-omadac-id/sites/site-1/networks/net-1"
	reply := func(w http.ResponseWriter) {
		_ = json.NewEncoder(w).Encode(APIResponse{Result: json.RawMessage(`{}`)})
	}
	guardOf := func(b map[string]any) map[string]any {
		g, _ := b["dhcpGuard"].(map[string]any)
		return g
	}
	srv := mockOpenAPIServer(t,
		map[string]http.HandlerFunc{
			base + "/param-check": func(w http.ResponseWriter, r *http.Request) {
				var b map[string]any
				_ = json.NewDecoder(r.Body).Decode(&b)
				m.paramGuard = guardOf(b)
				reply(w)
			},
			base + "/check": func(w http.ResponseWriter, r *http.Request) {
				var b map[string]any
				_ = json.NewDecoder(r.Body).Decode(&b)
				ln, _ := b["lanNetwork"].(map[string]any)
				m.checkGuard = guardOf(ln)
				reply(w)
			},
			base + "/devices/ports": func(w http.ResponseWriter, r *http.Request) { reply(w) },
			base + "/confirm": func(w http.ResponseWriter, r *http.Request) {
				var b map[string]any
				_ = json.NewDecoder(r.Body).Decode(&b)
				ln, _ := b["lanNetwork"].(map[string]any)
				m.putGuard = guardOf(ln)
				m.puts++
				reply(w)
			},
		},
		map[string]http.HandlerFunc{
			"/sites/site-1/setting/lan/networks": func(w http.ResponseWriter, r *http.Request) {
				page := `{"totalRows":1,"currentPage":1,"currentSize":100,"data":[` + m.raw + `]}`
				_ = json.NewEncoder(w).Encode(APIResponse{Result: json.RawMessage(page)})
			},
		})
	t.Cleanup(srv.Close)
	return srv
}

func TestUpdateInterfaceNetwork_DhcpGuardWireKeys(t *testing.T) {
	const raw = `{"id":"net-1","name":"n","purpose":"interface","dhcpGuard":{"enable":true,"mode":2,"extraKey":"x","dhcpSvr1":"1.1.1.1","dhcpSvr2":"2.2.2.2"}}`
	tests := []struct {
		name     string
		guard    NetworkDhcpGuard
		wantKeys []string
		wantSvr1 any
		wantSvr2 any
	}{
		{"plan nil carries both controller servers", NetworkDhcpGuard{Enable: true},
			[]string{"dhcpSvr1", "dhcpSvr2", "enable"}, "1.1.1.1", "2.2.2.2"},
		{"configured primary wins, secondary carried", NetworkDhcpGuard{Enable: true, DhcpSvr1: strPtr("10.0.0.1")},
			[]string{"dhcpSvr1", "dhcpSvr2", "enable"}, "10.0.0.1", "2.2.2.2"},
		{"explicit empty secondary leaves key out", NetworkDhcpGuard{Enable: true, DhcpSvr2: strPtr("")},
			[]string{"dhcpSvr1", "enable"}, "1.1.1.1", nil},
		{"guard off still carries servers, never mode", NetworkDhcpGuard{Enable: false},
			[]string{"dhcpSvr1", "dhcpSvr2", "enable"}, "1.1.1.1", "2.2.2.2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &ifaceMock{raw: raw}
			c := newTestClient(t, mock.server(t))
			_, err := c.UpdateInterfaceNetwork(context.Background(), "site-1", "net-1",
				&InterfaceNetworkCreateRequest{LanNetwork: InterfaceLanNetwork{Name: "n", DhcpGuard: tt.guard}})
			if err != nil {
				t.Fatalf("UpdateInterfaceNetwork: %v", err)
			}
			for step, g := range map[string]map[string]any{"param-check": mock.paramGuard, "check": mock.checkGuard, "confirm PUT": mock.putGuard} {
				if got := fmt.Sprint(sortedKeys(g)); got != fmt.Sprint(tt.wantKeys) {
					t.Errorf("%s dhcpGuard keys = %s, want %v (body %v)", step, got, tt.wantKeys, g)
				}
				if g["dhcpSvr1"] != tt.wantSvr1 || g["dhcpSvr2"] != tt.wantSvr2 || g["enable"] != tt.guard.Enable {
					t.Errorf("%s dhcpGuard = %v", step, g)
				}
			}
		})
	}
}

func TestUpdateInterfaceNetwork_RejectsEnabledGuardWithoutServer(t *testing.T) {
	mock := &ifaceMock{raw: `{"id":"net-1","name":"n","dhcpGuard":{}}`}
	c := newTestClient(t, mock.server(t))
	_, err := c.UpdateInterfaceNetwork(context.Background(), "site-1", "net-1",
		&InterfaceNetworkCreateRequest{LanNetwork: InterfaceLanNetwork{Name: "n", DhcpGuard: NetworkDhcpGuard{Enable: true}}})
	if err == nil {
		t.Fatal("want error")
	}
	if mock.puts != 0 || mock.paramGuard != nil {
		t.Errorf("nothing may be sent to the controller")
	}
}

func TestErrDhcpGuardNoServer_IsActionable(t *testing.T) {
	err := checkDhcpGuardAllowList(NetworkDhcpGuard{Enable: true})
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"DHCP is blocked", "allow-list is empty", "dhcp_guard_server_primary", "dhcp_guard_enable = false"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message %q missing %q", err.Error(), want)
		}
	}
}
