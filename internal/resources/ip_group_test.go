package resources

import (
	"context"
	"fmt"
	"testing"

	"github.com/Daily-Nerd/terraform-provider-omada/internal/client"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// =============================================================================
// normalizeIPEntry — unit tests for the pure canonicalization helper
// =============================================================================

// TestNormalizeIPEntry_BareHostNormalizesToSlash32 asserts that a bare host IP
// (no "/" present) is normalized to "ip/32".
func TestNormalizeIPEntry_BareHostNormalizesToSlash32(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"10.10.70.98", "10.10.70.98/32"},
		{"8.8.8.8", "8.8.8.8/32"},
		{"192.168.1.1", "192.168.1.1/32"},
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			got := normalizeIPEntry(tc.input)
			if got != tc.want {
				t.Errorf("normalizeIPEntry(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

// TestNormalizeIPEntry_CIDRUnchanged asserts that a CIDR string is returned
// unchanged (it already contains a slash and a mask).
func TestNormalizeIPEntry_CIDRUnchanged(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"10.10.10.0/24", "10.10.10.0/24"},
		{"192.168.1.0/24", "192.168.1.0/24"},
		{"10.10.70.98/32", "10.10.70.98/32"},
		{"0.0.0.0/0", "0.0.0.0/0"},
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			got := normalizeIPEntry(tc.input)
			if got != tc.want {
				t.Errorf("normalizeIPEntry(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

// =============================================================================
// Round-trip: config → wire → readback semantic equality
//
// These tests replace the former "plan modifier round-trip" tests. The plan
// modifier approach was invalid (plan modifier cannot change a config-set known
// value). The correct contract is now: config value is PRESERVED in state as-is
// (e.g. "10.10.70.98"), and when the API returns the canonical form
// ("10.10.70.98/32"), StringSemanticEquals treats them as equal — no diff.
// =============================================================================

// TestIPGroupEntry_RoundTrip_BareHostSemanticEqualsReadback verifies that the
// config value ("10.10.70.98") and the API readback ("10.10.70.98/32") are
// semantically equal via IPCIDRStringValue.StringSemanticEquals.
// This replaces the former round-trip test that relied on the (invalid) plan
// modifier normalizing the config value before comparison.
func TestIPGroupEntry_RoundTrip_BareHostSemanticEqualsReadback(t *testing.T) {
	ctx := context.Background()

	configValue := "10.10.70.98"

	// Step 1: SplitCIDR accepts bare host and produces {ip, mask:32}.
	ip, mask, err := client.SplitCIDR(configValue)
	if err != nil {
		t.Fatalf("SplitCIDR(%q): %v", configValue, err)
	}

	// Step 2: setStateFromAPI reconstructs CIDR string "10.10.70.98/32".
	readback := fmt.Sprintf("%s/%d", ip, mask)

	// Step 3: semantic equality must hold between config and readback.
	configVal := IPCIDRStringValue{StringValue: basetypes.NewStringValue(configValue)}
	readbackVal := IPCIDRStringValue{StringValue: basetypes.NewStringValue(readback)}

	equal, diags := configVal.StringSemanticEquals(ctx, readbackVal)
	if diags.HasError() {
		t.Fatalf("StringSemanticEquals diagnostics: %v", diags)
	}
	if !equal {
		t.Errorf("semantic equality: config=%q readback=%q — want semantically equal, got not equal", configValue, readback)
	}
}

// TestIPGroupEntry_RoundTrip_CIDRSemanticEqualsReadback verifies that CIDR
// inputs ("10.10.10.0/24") survive the round-trip and compare as semantically
// equal to their readback form (which is identical).
func TestIPGroupEntry_RoundTrip_CIDRSemanticEqualsReadback(t *testing.T) {
	ctx := context.Background()

	cases := []string{
		"10.10.10.0/24",
		"192.168.1.0/24",
		"10.10.70.98/32",
	}
	for _, configValue := range cases {
		t.Run(configValue, func(t *testing.T) {
			ip, mask, err := client.SplitCIDR(configValue)
			if err != nil {
				t.Fatalf("SplitCIDR(%q): %v", configValue, err)
			}
			readback := fmt.Sprintf("%s/%d", ip, mask)

			configVal := IPCIDRStringValue{StringValue: basetypes.NewStringValue(configValue)}
			readbackVal := IPCIDRStringValue{StringValue: basetypes.NewStringValue(readback)}

			equal, diags := configVal.StringSemanticEquals(ctx, readbackVal)
			if diags.HasError() {
				t.Fatalf("StringSemanticEquals diagnostics: %v", diags)
			}
			if !equal {
				t.Errorf("semantic equality: config=%q readback=%q — want semantically equal, got not equal", configValue, readback)
			}
		})
	}
}

// =============================================================================
// setStateFromAPI — always produces canonical ip/mask strings
// =============================================================================

// TestSetStateFromAPI_AlwaysProducesCanonicalCIDR verifies that setStateFromAPI
// always produces "ip/mask" strings for both /24 subnets and /32 host entries.
func TestSetStateFromAPI_AlwaysProducesCanonicalCIDR(t *testing.T) {
	r := &IPGroupResource{}
	ctx := context.Background()

	group := &client.IPGroup{
		ID:   "grp-1",
		Name: "Test Group",
		Type: 0,
		IPList: []client.IPGroupEntry{
			{IP: "10.10.50.0", Mask: 24, Description: ""},
			{IP: "10.10.70.98", Mask: 32, Description: ""},
		},
	}

	var model IPGroupResourceModel
	r.setStateFromAPI(ctx, &model, group)

	if len(model.IPList) != 2 {
		t.Fatalf("IPList len = %d, want 2", len(model.IPList))
	}

	want0 := "10.10.50.0/24"
	if got := model.IPList[0].IP.ValueString(); got != want0 {
		t.Errorf("IPList[0].IP = %q, want %q", got, want0)
	}

	want1 := "10.10.70.98/32"
	if got := model.IPList[1].IP.ValueString(); got != want1 {
		t.Errorf("IPList[1].IP = %q, want %q", got, want1)
	}
}

// =============================================================================
// ModifyPlan: computed `type` must not show "(known after apply)" on update
// =============================================================================

func ipGroupPlanFor(t *testing.T, r *IPGroupResource, m IPGroupResourceModel) (resource.SchemaResponse, tfsdk.Plan) {
	t.Helper()
	ctx := context.Background()
	var sresp resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sresp)
	plan := tfsdk.Plan{Schema: sresp.Schema, Raw: tftypes.NewValue(sresp.Schema.Type().TerraformType(ctx), nil)}
	if diags := plan.Set(ctx, &m); diags.HasError() {
		t.Fatalf("plan.Set: %v", diags)
	}
	return sresp, plan
}

func ipGroupEntry(ip string, ports ...string) IPGroupEntryModel {
	e := IPGroupEntryModel{
		IP:       IPCIDRStringValue{StringValue: basetypes.NewStringValue(ip)},
		PortList: types.ListNull(types.StringType),
	}
	if len(ports) > 0 {
		vals := make([]attr.Value, len(ports))
		for i, p := range ports {
			vals[i] = types.StringValue(p)
		}
		e.PortList = types.ListValueMust(types.StringType, vals)
	}
	return e
}

// TestIPGroup_ModifyPlan_TypeIsKnownOnUpdate asserts that an in-place update
// plans a concrete `type` derived from ip_list (the same owner Create/Update
// use), instead of leaving it unknown. The type is not frozen: adding ports
// legitimately moves a group from type 0 to type 1.
func TestIPGroup_ModifyPlan_TypeIsKnownOnUpdate(t *testing.T) {
	tests := []struct {
		name    string
		entries []IPGroupEntryModel
		want    int64
	}{
		{"ip only stays 0", []IPGroupEntryModel{ipGroupEntry("10.0.0.0/24")}, 0},
		{"ports move to 1", []IPGroupEntryModel{ipGroupEntry("10.0.0.0/24", "80", "7000-7100")}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			r := &IPGroupResource{}
			m := IPGroupResourceModel{
				ID:     types.StringValue("ipg-1"),
				SiteID: types.StringValue("site-1"),
				Name:   types.StringValue("g"),
				Type:   types.Int64Unknown(), // what the framework plans for an unmodified Computed attr on diff
				IPList: tt.entries,
			}
			sresp, plan := ipGroupPlanFor(t, r, m)
			state := tfsdk.State{Schema: sresp.Schema, Raw: plan.Raw}
			req := resource.ModifyPlanRequest{Plan: plan, State: state}
			resp := &resource.ModifyPlanResponse{Plan: plan}

			r.ModifyPlan(ctx, req, resp)

			var got IPGroupResourceModel
			if diags := resp.Plan.Get(ctx, &got); diags.HasError() {
				t.Fatalf("plan.Get: %v", diags)
			}
			if got.Type.IsUnknown() || got.Type.ValueInt64() != tt.want {
				t.Errorf("planned type = %s, want known %d", got.Type, tt.want)
			}
		})
	}
}
