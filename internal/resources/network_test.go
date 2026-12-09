package resources

import (
	"context"
	"strings"
	"testing"

	"github.com/Daily-Nerd/terraform-provider-omada/internal/client"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// TestNetwork_BuildFromModel_AllFields verifies every schema field on
// NetworkResourceModel flows into the API client struct. Catches drift
// when a field is added to the schema but not plumbed into the request
// payload.
func TestNetwork_BuildFromModel_AllFields(t *testing.T) {
	ctx := context.Background()

	ifaceIDs, _ := types.ListValueFrom(ctx, types.StringType, []string{"1_b59d", "2_2b95"})

	model := &NetworkResourceModel{
		Name:               types.StringValue("trusted"),
		Purpose:            types.StringValue("interface"),
		VlanID:             types.Int64Value(10),
		GatewaySubnet:      types.StringValue("10.10.10.1/24"),
		DHCPEnabled:        types.BoolValue(true),
		DHCPStart:          types.StringValue("10.10.10.100"),
		DHCPEnd:            types.StringValue("10.10.10.250"),
		DHCPLeaseTime:      types.Int64Value(720),
		DHCPDnsSource:      types.StringValue("auto"),
		IGMPSnoopEnable:    types.BoolValue(true),
		LanInterfaceIds:    ifaceIDs,
		Application:        types.Int64Value(0),
		VlanType:           types.Int64Value(0),
		Isolation:          types.BoolValue(true),
		FastLeaveEnable:    types.BoolValue(true),
		MldSnoopEnable:     types.BoolValue(true),
		DhcpV6GuardEnable:  types.BoolValue(true),
		DhcpGuardEnable:    types.BoolValue(true),
		DhcpL2RelayEnable:  types.BoolValue(true),
		PortalEnable:       types.BoolValue(false),
		AccessControlRule:  types.BoolValue(true),
		RateLimitEnable:    types.BoolValue(true),
		ArpDetectionEnable: types.BoolValue(true),
	}

	var buildErrs []error
	got := buildNetworkFromModel(ctx, model, &buildErrs)
	if len(buildErrs) > 0 {
		t.Fatalf("buildNetworkFromModel errors: %v", buildErrs)
	}
	if got == nil {
		t.Fatal("buildNetworkFromModel returned nil")
	}

	checks := []struct {
		field string
		got   any
		want  any
	}{
		{"Name", got.Name, "trusted"},
		{"Purpose", got.Purpose, "interface"},
		{"Vlan", got.Vlan, 10},
		{"GatewaySubnet", got.GatewaySubnet, "10.10.10.1/24"},
		{"IGMPSnoopEnable", got.IGMPSnoopEnable, true},
		{"Application", got.Application, 0},
		{"VlanType", got.VlanType, 0},
		{"Isolation", got.Isolation, true},
		{"FastLeaveEnable", got.FastLeaveEnable, true},
		{"MldSnoopEnable", got.MldSnoopEnable, true},
		{"DhcpL2RelayEnable", got.DhcpL2RelayEnable, true},
		{"Portal", got.Portal, false},
		{"AccessControlRule", got.AccessControlRule, true},
		{"RateLimit", got.RateLimit, true},
		{"ArpDetectionEnable", got.ArpDetectionEnable, true},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.field, c.got, c.want)
		}
	}

	if got.DhcpV6Guard == nil || !got.DhcpV6Guard.Enable {
		t.Error("DhcpV6Guard should be enabled")
	}
	if got.DhcpGuard == nil || !got.DhcpGuard.Enable {
		t.Error("DhcpGuard should be enabled")
	}

	if got.DHCPSettings == nil {
		t.Fatal("DHCPSettings is nil")
	}
	d := got.DHCPSettings
	if !d.Enable || d.IPAddrStart != "10.10.10.100" || d.IPAddrEnd != "10.10.10.250" {
		t.Errorf("DHCP basics wrong: %+v", d)
	}
	if d.LeaseTime != 720 {
		t.Errorf("LeaseTime = %d, want 720", d.LeaseTime)
	}
	if d.Dhcpns != "auto" {
		t.Errorf("Dhcpns = %q, want auto", d.Dhcpns)
	}

	if len(got.InterfaceIds) != 2 || got.InterfaceIds[0] != "1_b59d" || got.InterfaceIds[1] != "2_2b95" {
		t.Errorf("InterfaceIds = %v", got.InterfaceIds)
	}
}

// TestNetwork_ApplyToModel_VlanPurposeNullsDhcp verifies that purpose=vlan
// networks have gateway/dhcp fields nulled in state to avoid perpetual
// diff against L2-only VLANs.
func TestNetwork_ApplyToModel_VlanPurposeNullsDhcp(t *testing.T) {
	ctx := context.Background()

	n := &client.Network{
		ID:      "net-1",
		Name:    "iot",
		Purpose: "vlan",
		Vlan:    50,
		// Even if API returns these, they should be nulled because
		// purpose=vlan means L2-only.
		GatewaySubnet: "10.10.50.1/24",
		DHCPSettings:  &client.DHCPSettings{Enable: true, IPAddrStart: "x"},
	}

	state := &NetworkResourceModel{}
	if err := applyNetworkToModel(ctx, state, n); err != nil {
		t.Fatalf("applyNetworkToModel: %v", err)
	}

	if !state.GatewaySubnet.IsNull() {
		t.Error("GatewaySubnet should be null for purpose=vlan")
	}
	if !state.DHCPEnabled.IsNull() {
		t.Error("DHCPEnabled should be null for purpose=vlan")
	}
	if !state.DHCPStart.IsNull() {
		t.Error("DHCPStart should be null for purpose=vlan")
	}
	if !state.DHCPLeaseTime.IsNull() {
		t.Error("DHCPLeaseTime should be null for purpose=vlan")
	}
	if !state.DHCPDnsSource.IsNull() {
		t.Error("DHCPDnsSource should be null for purpose=vlan")
	}
}

// TestNetwork_ApplyToModel_InterfacePurposeAllFields verifies the full
// purpose=interface read path covers every newly-surfaced field.
func TestNetwork_ApplyToModel_InterfacePurposeAllFields(t *testing.T) {
	ctx := context.Background()

	n := &client.Network{
		ID:                 "net-1",
		Name:               "trusted",
		Purpose:            "interface",
		Vlan:               10,
		GatewaySubnet:      "10.10.10.1/24",
		IGMPSnoopEnable:    true,
		InterfaceIds:       []string{"1_b59d"},
		Application:        0,
		VlanType:           0,
		Isolation:          true,
		FastLeaveEnable:    true,
		MldSnoopEnable:     true,
		DhcpL2RelayEnable:  true,
		Portal:             true,
		AccessControlRule:  true,
		RateLimit:          true,
		ArpDetectionEnable: true,
		DhcpV6Guard:        &client.DhcpGuardSettings{Enable: true},
		DhcpGuard:          &client.NetworkDhcpGuard{Enable: true},
		DHCPSettings: &client.DHCPSettings{
			Enable:      true,
			IPAddrStart: "10.10.10.100",
			IPAddrEnd:   "10.10.10.250",
			LeaseTime:   720,
			Dhcpns:      "manual",
		},
	}

	state := &NetworkResourceModel{}
	if err := applyNetworkToModel(ctx, state, n); err != nil {
		t.Fatalf("applyNetworkToModel: %v", err)
	}

	if !state.Isolation.ValueBool() {
		t.Error("Isolation should be true")
	}
	if !state.FastLeaveEnable.ValueBool() {
		t.Error("FastLeaveEnable should be true")
	}
	if !state.MldSnoopEnable.ValueBool() {
		t.Error("MldSnoopEnable should be true")
	}
	if !state.DhcpV6GuardEnable.ValueBool() {
		t.Error("DhcpV6GuardEnable should be true")
	}
	if !state.DhcpGuardEnable.ValueBool() {
		t.Error("DhcpGuardEnable should be true")
	}
	if !state.DhcpL2RelayEnable.ValueBool() {
		t.Error("DhcpL2RelayEnable should be true")
	}
	if !state.PortalEnable.ValueBool() {
		t.Error("PortalEnable should be true")
	}
	if !state.AccessControlRule.ValueBool() {
		t.Error("AccessControlRule should be true")
	}
	if !state.RateLimitEnable.ValueBool() {
		t.Error("RateLimitEnable should be true")
	}
	if !state.ArpDetectionEnable.ValueBool() {
		t.Error("ArpDetectionEnable should be true")
	}
	if state.DHCPLeaseTime.ValueInt64() != 720 {
		t.Errorf("DHCPLeaseTime = %d, want 720", state.DHCPLeaseTime.ValueInt64())
	}
	if state.DHCPDnsSource.ValueString() != "manual" {
		t.Errorf("DHCPDnsSource = %q, want manual", state.DHCPDnsSource.ValueString())
	}
}

// TestNetwork_BuildFromModel_DhcpDefaultsWhenUnset asserts that
// buildNetworkFromModel injects controller-friendly default values for
// `leasetime` and `dhcpns` when DHCP is enabled but those fields are null
// (i.e. unset by the caller). Without these defaults the controller
// rejects the PATCH with API error -1001 because `omitempty` drops the
// zero-value `leasetime: 0` and empty `dhcpns: ""`.
//
// Regression for: vlan->interface purpose flip on the live OC200 + ER707,
// homelab-network PR #23 first apply.
func TestNetwork_BuildFromModel_DhcpDefaultsWhenUnset(t *testing.T) {
	ctx := context.Background()

	ifaceIDs, _ := types.ListValueFrom(ctx, types.StringType, []string{"2_2b95"})

	model := &NetworkResourceModel{
		Name:          types.StringValue("cameras"),
		Purpose:       types.StringValue("interface"),
		VlanID:        types.Int64Value(60),
		GatewaySubnet: types.StringValue("10.10.60.1/24"),
		DHCPEnabled:   types.BoolValue(true),
		DHCPStart:     types.StringValue("10.10.60.100"),
		DHCPEnd:       types.StringValue("10.10.60.250"),
		// DHCPLeaseTime and DHCPDnsSource intentionally NOT set —
		// simulates the conf/home.tfvars usage where these are Computed
		// and unknown at plan time.
		DHCPLeaseTime:      types.Int64Null(),
		DHCPDnsSource:      types.StringNull(),
		IGMPSnoopEnable:    types.BoolValue(false),
		LanInterfaceIds:    ifaceIDs,
		Application:        types.Int64Value(0),
		VlanType:           types.Int64Value(0),
		Isolation:          types.BoolValue(false),
		FastLeaveEnable:    types.BoolValue(false),
		MldSnoopEnable:     types.BoolValue(false),
		DhcpV6GuardEnable:  types.BoolValue(false),
		DhcpGuardEnable:    types.BoolValue(false),
		DhcpL2RelayEnable:  types.BoolValue(false),
		PortalEnable:       types.BoolValue(false),
		AccessControlRule:  types.BoolValue(false),
		RateLimitEnable:    types.BoolValue(false),
		ArpDetectionEnable: types.BoolValue(false),
	}

	var buildErrs []error
	got := buildNetworkFromModel(ctx, model, &buildErrs)
	if len(buildErrs) > 0 {
		t.Fatalf("buildNetworkFromModel errors: %v", buildErrs)
	}
	if got == nil || got.DHCPSettings == nil {
		t.Fatal("DHCPSettings is nil — should be populated with defaults")
	}

	if got.DHCPSettings.LeaseTime != 120 {
		t.Errorf("LeaseTime = %d, want 120 (controller default)", got.DHCPSettings.LeaseTime)
	}
	if got.DHCPSettings.Dhcpns != "auto" {
		t.Errorf("Dhcpns = %q, want \"auto\" (controller default)", got.DHCPSettings.Dhcpns)
	}
	if !got.DHCPSettings.Enable {
		t.Error("DHCPSettings.Enable should be true")
	}
	if got.DHCPSettings.IPAddrStart != "10.10.60.100" || got.DHCPSettings.IPAddrEnd != "10.10.60.250" {
		t.Errorf("DHCP range wrong: %+v", got.DHCPSettings)
	}
}

// TestNetwork_BuildFromModel_DhcpDefaultsRespectExplicitValues asserts
// that explicit user-supplied values for leasetime and dhcpns are NOT
// overridden by the default-injection logic. Defaults only fire when
// the field is zero/empty.
func TestNetwork_BuildFromModel_DhcpDefaultsRespectExplicitValues(t *testing.T) {
	ctx := context.Background()

	ifaceIDs, _ := types.ListValueFrom(ctx, types.StringType, []string{"2_2b95"})

	model := &NetworkResourceModel{
		Name:               types.StringValue("servers"),
		Purpose:            types.StringValue("interface"),
		VlanID:             types.Int64Value(70),
		GatewaySubnet:      types.StringValue("10.10.70.1/24"),
		DHCPEnabled:        types.BoolValue(true),
		DHCPStart:          types.StringValue("10.10.70.100"),
		DHCPEnd:            types.StringValue("10.10.70.250"),
		DHCPLeaseTime:      types.Int64Value(14400), // explicit
		DHCPDnsSource:      types.StringValue("manual"),
		IGMPSnoopEnable:    types.BoolValue(false),
		LanInterfaceIds:    ifaceIDs,
		Application:        types.Int64Value(0),
		VlanType:           types.Int64Value(0),
		Isolation:          types.BoolValue(false),
		FastLeaveEnable:    types.BoolValue(false),
		MldSnoopEnable:     types.BoolValue(false),
		DhcpV6GuardEnable:  types.BoolValue(false),
		DhcpGuardEnable:    types.BoolValue(false),
		DhcpL2RelayEnable:  types.BoolValue(false),
		PortalEnable:       types.BoolValue(false),
		AccessControlRule:  types.BoolValue(false),
		RateLimitEnable:    types.BoolValue(false),
		ArpDetectionEnable: types.BoolValue(false),
	}

	var buildErrs []error
	got := buildNetworkFromModel(ctx, model, &buildErrs)
	if len(buildErrs) > 0 || got == nil || got.DHCPSettings == nil {
		t.Fatalf("buildNetworkFromModel failed: errs=%v got=%v", buildErrs, got)
	}

	if got.DHCPSettings.LeaseTime != 14400 {
		t.Errorf("LeaseTime = %d, want 14400 (user-supplied, must not be overridden)", got.DHCPSettings.LeaseTime)
	}
	if got.DHCPSettings.Dhcpns != "manual" {
		t.Errorf("Dhcpns = %q, want \"manual\" (user-supplied, must not be overridden)", got.DHCPSettings.Dhcpns)
	}
}

// TestNetwork_AccessControlRuleEnable_NoDefault asserts that the
// access_control_rule_enable schema attribute carries NO static Default value.
//
// Background: booldefault.StaticBool(false) caused Terraform plan-time
// inconsistency ("was cty.False, but now cty.True") on networks referenced by
// gateway ACL rules, because the Omada controller auto-enables the flag as a
// side-effect of ACL membership. Without a default the attribute is
// Computed/Unknown at plan time — Terraform accepts whatever the post-apply
// Read returns, which is the correct behaviour since the controller owns the
// flag.
func TestNetwork_AccessControlRuleEnable_NoDefault(t *testing.T) {
	r := &NetworkResource{}
	var resp resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &resp)

	attr, ok := resp.Schema.Attributes["access_control_rule_enable"]
	if !ok {
		t.Fatal("access_control_rule_enable attribute not found in schema")
	}

	boolAttr, ok := attr.(schema.BoolAttribute)
	if !ok {
		t.Fatalf("access_control_rule_enable is not a schema.BoolAttribute, got %T", attr)
	}

	if boolAttr.Default != nil {
		t.Errorf("access_control_rule_enable must have no Default (got %v); "+
			"a static false default causes plan-time inconsistency when the "+
			"Omada controller auto-enables the flag via ACL membership", boolAttr.Default)
	}
}

// TestNetwork_AccessControlRuleEnable_ReadMapsControllerValue asserts that
// applyNetworkToModel correctly propagates the controller-returned value for
// access_control_rule_enable into state, regardless of the prior state value.
//
// This covers the post-apply refresh path: after the controller auto-enables
// the flag (true), the Read call must store true in state — not the plan-time
// false that would have caused inconsistency under the old static default.
func TestNetwork_AccessControlRuleEnable_ReadMapsControllerValue(t *testing.T) {
	ctx := context.Background()

	// Simulate: controller returns true (flag auto-enabled by ACL membership).
	n := &client.Network{
		ID:                "net-servers",
		Name:              "servers",
		Purpose:           "interface",
		Vlan:              10,
		GatewaySubnet:     "10.10.10.1/24",
		AccessControlRule: true, // controller-owned side-effect
	}

	// Prior state had false — this is what was planned under the old default.
	state := &NetworkResourceModel{
		AccessControlRule: types.BoolValue(false),
	}

	if err := applyNetworkToModel(ctx, state, n); err != nil {
		t.Fatalf("applyNetworkToModel: %v", err)
	}

	if !state.AccessControlRule.ValueBool() {
		t.Error("state.AccessControlRule should be true after controller returned true; " +
			"Read must accept controller-owned value without inconsistency")
	}
}

func TestNetwork_BuildFromModel_DhcpGuardServers(t *testing.T) {
	tests := []struct {
		name      string
		primary   types.String
		secondary types.String
		wantSvr1  *string
		wantSvr2  *string
	}{
		{"unconfigured (null) emits nothing", types.StringNull(), types.StringNull(), nil, nil},
		{"unknown emits nothing", types.StringUnknown(), types.StringUnknown(), nil, nil},
		{"configured values are sent", types.StringValue("10.40.0.1"), types.StringValue("10.40.0.2"), ptr("10.40.0.1"), ptr("10.40.0.2")},
		{"configured empty is sent so it can clear", types.StringValue("10.40.0.1"), types.StringValue(""), ptr("10.40.0.1"), ptr("")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var errs []error
			got := buildNetworkFromModel(context.Background(), &NetworkResourceModel{
				Name:                     types.StringValue("n"),
				DhcpGuardEnable:          types.BoolValue(true),
				DhcpGuardServerPrimary:   tt.primary,
				DhcpGuardServerSecondary: tt.secondary,
			}, &errs)
			if got.DhcpGuard == nil {
				t.Fatal("DhcpGuard nil")
			}
			if !equalStrPtr(got.DhcpGuard.DhcpSvr1, tt.wantSvr1) || !equalStrPtr(got.DhcpGuard.DhcpSvr2, tt.wantSvr2) {
				t.Errorf("servers = %v/%v, want %v/%v", deref(got.DhcpGuard.DhcpSvr1), deref(got.DhcpGuard.DhcpSvr2), deref(tt.wantSvr1), deref(tt.wantSvr2))
			}
		})
	}
}

func ptr(s string) *string { return &s }

func deref(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func equalStrPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func TestNetwork_ApplyToModel_DhcpGuardServers(t *testing.T) {
	svr1, svr2 := "10.20.0.1", "10.20.0.2"
	tests := []struct {
		name  string
		guard *client.NetworkDhcpGuard
		want1 string
		want2 string
	}{
		{"both present", &client.NetworkDhcpGuard{Enable: true, DhcpSvr1: &svr1, DhcpSvr2: &svr2}, svr1, svr2},
		{"cleared secondary (key absent) reads back as empty, matching a configured empty string", &client.NetworkDhcpGuard{Enable: true, DhcpSvr1: &svr1}, svr1, ""},
		{"only secondary present reads primary as empty", &client.NetworkDhcpGuard{Enable: false, DhcpSvr2: &svr2}, "", svr2},
		{"guard object with no server keys reads both as empty", &client.NetworkDhcpGuard{}, "", ""},
		{"no guard object reads as empty", nil, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var m NetworkResourceModel
			err := applyNetworkToModel(context.Background(), &m, &client.Network{Name: "n", Purpose: "vlan", DhcpGuard: tt.guard})
			if err != nil {
				t.Fatal(err)
			}
			if m.DhcpGuardServerPrimary.ValueString() != tt.want1 || m.DhcpGuardServerPrimary.IsNull() {
				t.Errorf("primary = %v, want %q", m.DhcpGuardServerPrimary, tt.want1)
			}
			if m.DhcpGuardServerSecondary.ValueString() != tt.want2 || m.DhcpGuardServerSecondary.IsNull() {
				t.Errorf("secondary = %v, want %q", m.DhcpGuardServerSecondary, tt.want2)
			}
		})
	}
}

func TestNetwork_ValidateDhcpGuardConfig(t *testing.T) {
	tests := []struct {
		name      string
		enable    types.Bool
		primary   types.String
		secondary types.String
		wantErr   bool
	}{
		{"enabled with explicit empty primary", types.BoolValue(true), types.StringValue(""), types.StringNull(), true},
		{"enabled with primary", types.BoolValue(true), types.StringValue("10.0.0.1"), types.StringNull(), false},
		{"enabled with unconfigured primary may come from controller", types.BoolValue(true), types.StringNull(), types.StringNull(), false},
		{"enabled with unknown primary", types.BoolValue(true), types.StringUnknown(), types.StringNull(), false},
		{"unknown enable with empty primary", types.BoolUnknown(), types.StringValue(""), types.StringNull(), false},
		{"disabled with empty primary", types.BoolValue(false), types.StringValue(""), types.StringNull(), false},
		{"invalid primary", types.BoolValue(false), types.StringValue("not-an-ip"), types.StringNull(), true},
		{"ipv6 primary rejected", types.BoolValue(false), types.StringValue("fe80::1"), types.StringNull(), true},
		{"invalid secondary", types.BoolValue(false), types.StringNull(), types.StringValue("300.1.1.1"), true},
		{"empty secondary allowed", types.BoolValue(true), types.StringValue("10.0.0.1"), types.StringValue(""), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateDhcpGuardConfig(tt.enable, tt.primary, tt.secondary)
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestNetwork_SchemaHasDhcpGuardServers(t *testing.T) {
	var resp resource.SchemaResponse
	(&NetworkResource{}).Schema(context.Background(), resource.SchemaRequest{}, &resp)
	for _, name := range []string{"dhcp_guard_server_primary", "dhcp_guard_server_secondary"} {
		a, ok := resp.Schema.Attributes[name].(schema.StringAttribute)
		if !ok {
			t.Fatalf("%s missing or not a string attribute", name)
		}
		if !a.Optional || !a.Computed {
			t.Errorf("%s must be Optional+Computed", name)
		}
		if len(a.PlanModifiers) == 0 {
			t.Errorf("%s needs UseStateForUnknown", name)
		}
	}
}

// validateNetworkConfig runs ValidateConfig against a config where every
// attribute is null except the ones in set.
func validateNetworkConfig(t *testing.T, set map[string]tftypes.Value) diag.Diagnostics {
	t.Helper()
	ctx := context.Background()
	var sresp resource.SchemaResponse
	(&NetworkResource{}).Schema(ctx, resource.SchemaRequest{}, &sresp)
	objType := sresp.Schema.Type().TerraformType(ctx).(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for name, typ := range objType.AttributeTypes {
		vals[name] = tftypes.NewValue(typ, nil)
	}
	for k, v := range set {
		vals[k] = v
	}
	var resp resource.ValidateConfigResponse
	(&NetworkResource{}).ValidateConfig(ctx, resource.ValidateConfigRequest{
		Config: tfsdk.Config{Schema: sresp.Schema, Raw: tftypes.NewValue(objType, vals)},
	}, &resp)
	return resp.Diagnostics
}

func TestNetwork_ValidateConfig_DhcpGuardWarning(t *testing.T) {
	str := func(s string) tftypes.Value { return tftypes.NewValue(tftypes.String, s) }
	boolV := func(b bool) tftypes.Value { return tftypes.NewValue(tftypes.Bool, b) }
	unknownBool := tftypes.NewValue(tftypes.Bool, tftypes.UnknownValue)

	tests := []struct {
		name     string
		set      map[string]tftypes.Value
		wantWarn bool
		wantErr  bool
	}{
		{"enabled, primary null: warn", map[string]tftypes.Value{"dhcp_guard_enable": boolV(true)}, true, false},
		{"enabled, primary set: no warning", map[string]tftypes.Value{"dhcp_guard_enable": boolV(true), "dhcp_guard_server_primary": str("10.0.0.1")}, false, false},
		{"disabled, primary null: no warning", map[string]tftypes.Value{"dhcp_guard_enable": boolV(false)}, false, false},
		{"enable unknown, primary null: no warning", map[string]tftypes.Value{"dhcp_guard_enable": unknownBool}, false, false},
		{"enable not configured: no warning", map[string]tftypes.Value{}, false, false},
		{"enabled, explicit empty primary: error, not warning", map[string]tftypes.Value{"dhcp_guard_enable": boolV(true), "dhcp_guard_server_primary": str("")}, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := validateNetworkConfig(t, tt.set)
			if d.HasError() != tt.wantErr {
				t.Errorf("HasError = %v, want %v: %v", d.HasError(), tt.wantErr, d)
			}
			if got := d.WarningsCount() > 0; got != tt.wantWarn {
				t.Errorf("warning = %v, want %v: %v", got, tt.wantWarn, d)
			}
			if tt.wantWarn && d.WarningsCount() > 0 {
				w := d.Warnings()[0]
				if !strings.Contains(w.Detail(), "blocks all DHCP") || !strings.Contains(w.Detail(), "dhcp_guard_server_primary") {
					t.Errorf("warning detail not actionable: %q", w.Detail())
				}
			}
		})
	}
}

func TestNetwork_DhcpGuardEnableDescriptionStatesHazard(t *testing.T) {
	var resp resource.SchemaResponse
	(&NetworkResource{}).Schema(context.Background(), resource.SchemaRequest{}, &resp)
	a := resp.Schema.Attributes["dhcp_guard_enable"].(schema.BoolAttribute)
	if !strings.Contains(a.Description, "blocks ALL DHCP") {
		t.Errorf("description missing hazard: %q", a.Description)
	}
}
