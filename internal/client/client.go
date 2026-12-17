package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
	"time"
)

// Client is the Omada Controller API client.
//
// Two mutexes are used intentionally:
//   - mu serializes the auth bootstrap (controller info + login) inside
//     ensureAuth so concurrent callers don't all log in at once.
//   - createMu serializes the openapi/v1 network create POST. The controller
//     serializes gateway-device provisioning server-side and does NOT queue;
//     when more than ~5 concurrent /networks/confirm requests land it returns
//     "API error -1: General error" on the overflow. Holding a separate mutex
//     here (instead of reusing c.mu) avoids a deadlock against ensureAuth,
//     which is called from inside CreateInterfaceNetwork and also takes c.mu.
type Client struct {
	baseURL    string
	username   string
	password   string
	omadacID   string
	token      string
	httpClient *http.Client
	mu         sync.Mutex
	createMu   sync.Mutex
	readOnly   bool
}

// ErrReadOnly is returned when a write operation is attempted in read-only mode.
var ErrReadOnly = fmt.Errorf("operation blocked: provider is in read_only mode — only data sources and imports are allowed")

// ErrNotFound is returned when a requested resource does not exist on the
// controller. Callers (resource Read methods) should check errors.Is(err,
// ErrNotFound) and call resp.State.RemoveResource(ctx) to model drift
// gracefully instead of surfacing a hard error.
var ErrNotFound = fmt.Errorf("not found")

// APIResponse is the standard response envelope from the Omada API.
type APIResponse struct {
	ErrorCode int             `json:"errorCode"`
	Msg       string          `json:"msg"`
	Result    json.RawMessage `json:"result"`
}

// PaginatedResult wraps paginated list responses.
type PaginatedResult struct {
	TotalRows   int             `json:"totalRows"`
	CurrentPage int             `json:"currentPage"`
	CurrentSize int             `json:"currentSize"`
	Data        json.RawMessage `json:"data"`
}

// ControllerInfo holds the controller metadata returned by /api/info.
type ControllerInfo struct {
	OmadacID      string `json:"omadacId"`
	ControllerVer string `json:"controllerVer"`
	APIVer        string `json:"apiVer"`
	Type          int    `json:"type"`
}

// LoginResult holds the login response.
type LoginResult struct {
	Token string `json:"token"`
}

// Site represents an Omada site (full details from GET /api/v2/sites/{id}).
type Site struct {
	ID       string `json:"id"`
	Key      string `json:"key,omitempty"`
	Name     string `json:"name"`
	Type     int    `json:"type,omitempty"`
	Region   string `json:"region,omitempty"`
	TimeZone string `json:"timeZone,omitempty"`
	Scenario string `json:"scenario,omitempty"`
}

// SiteCreateRequest is the payload for POST /api/v2/sites.
type SiteCreateRequest struct {
	Name                 string              `json:"name"`
	Region               string              `json:"region"`
	TimeZone             string              `json:"timeZone"`
	Scenario             string              `json:"scenario"`
	Type                 int                 `json:"type"`
	DeviceAccountSetting *DeviceAccountInput `json:"deviceAccountSetting,omitempty"`
}

// DeviceAccountInput is the device account payload for site creation.
type DeviceAccountInput struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// SiteCreateResult is the response from POST /api/v2/sites.
type SiteCreateResult struct {
	SiteID string `json:"siteId"`
}

// SiteSettingUpdate is the payload for PATCH /sites/{id}/setting to update site-level fields.
type SiteSettingUpdate struct {
	Site *SiteSettingFields `json:"site"`
}

// SiteSettingFields holds the updatable site fields sent inside the "site" key.
type SiteSettingFields struct {
	Name     string `json:"name,omitempty"`
	Region   string `json:"region,omitempty"`
	TimeZone string `json:"timeZone,omitempty"`
	Scenario string `json:"scenario,omitempty"`
}

// DhcpIPRange is a single start/end pair inside a multi-range DHCP pool.
type DhcpIPRange struct {
	IPAddrStart string `json:"ipaddrStart"`
	IPAddrEnd   string `json:"ipaddrEnd"`
}

// DHCPSettings holds DHCP server configuration for a network.
type DHCPSettings struct {
	Enable      bool   `json:"enable"`
	IPAddrStart string `json:"ipaddrStart,omitempty"`
	IPAddrEnd   string `json:"ipaddrEnd,omitempty"`
	LeaseTime   int    `json:"leasetime,omitempty"`
	// Dhcpns is the DNS source: "auto" (use gateway DNS) or "manual"
	// (use PriDns / SecondaryDns fields). Optional — controller defaults
	// to "auto". The legacy /api/v2 list endpoint returns the same
	// openapi/v1 wire format here ("dhcpns", "priDns", "sndDns").
	Dhcpns string `json:"dhcpns,omitempty"`
	// PriDns / SecondaryDns are the per-network DNS servers handed out as
	// DHCP option 6 when Dhcpns == "manual". Empty strings are stripped via
	// omitempty so the controller falls back to gateway DNS in "auto" mode.
	// Wire names (dhcpns, priDns, sndDns) are pinned by
	// testdata/network_confirm_dhcp_manual_dns.json, captured from the
	// controller UI's PUT .../networks/{id}/confirm.
	// Previous field names (Dhcpns1/Dhcpns2 with tags dhcpns1/dhcpns2) were
	// wrong — the controller's /api/v2 GET emits openapi/v1-style tags, so
	// the old names silently dropped priDns on Read after Update.
	PriDns       string `json:"priDns,omitempty"`
	SecondaryDns string `json:"sndDns,omitempty"`
	// IPRangePool enables multiple IP range pools per DHCP scope. Mutually
	// exclusive with the single IPAddrStart/IPAddrEnd pair on some
	// firmware versions; consult controller behavior before mixing.
	IPRangePool []DhcpIPRange `json:"ipRangePool,omitempty"`
	// IPRangeStart / IPRangeEnd are the uint32-encoded form the controller
	// computes and echoes back from /api/v2 GET. Captured for the
	// read-merge path so /openapi/v1/.../networks/{id}/check sees the
	// fields it already knows about. omitempty so legacy POST/PATCH
	// bodies (which never set them) do not start sending zeros and
	// thereby invalidate the pool.
	IPRangeStart int64 `json:"ipRangeStart,omitempty"`
	IPRangeEnd   int64 `json:"ipRangeEnd,omitempty"`
	// GatewayMode is the DHCP gateway mode the openapi/v1 endpoint expects
	// in the echoed-back body ("auto" on standard LANs). Captured here so
	// the read-merge can carry it through; legacy /api/v2 may omit it.
	GatewayMode string `json:"gatewayMode,omitempty"`
	// Options is the controller's custom DHCP option array. Captured to
	// preserve it through the read-merge — provider does not model it yet.
	Options []interface{} `json:"options,omitempty"`
}

// DhcpGuardSettings holds DHCP guard toggles (DHCPv4 or DHCPv6).
type DhcpGuardSettings struct {
	Enable bool `json:"enable"`
}

// NetworkDhcpGuard is the DHCPv4 guard object on a LAN network. It is a
// dedicated type (not DhcpGuardSettings) because DhcpGuardSettings is shared
// with dhcpv6Guard and port_profile dhcpL2RelaySettings; adding server fields
// there would leak keys into those payloads.
//
// The controller replaces the whole nested object on PATCH, so fields the
// provider does not manage (e.g. "mode") are captured in Extra on decode and
// re-emitted on encode instead of being silently wiped.
type NetworkDhcpGuard struct {
	Enable bool
	// DhcpSvr1/DhcpSvr2 are pointers so "not configured" (nil, key omitted)
	// differs from "configured empty" (explicit clear: key omitted from the
	// wire body, never sent as "").
	DhcpSvr1 *string
	DhcpSvr2 *string
	// Extra holds every other key the controller returned (mode, future
	// fields). Carried through verbatim.
	Extra map[string]any
}

// MarshalJSON emits Extra first, then overlays the managed keys on top.
func (g NetworkDhcpGuard) MarshalJSON() ([]byte, error) {
	out := make(map[string]any, len(g.Extra)+3)
	for k, v := range g.Extra {
		out[k] = v
	}
	out["enable"] = g.Enable
	// A pointer to "" is an explicit clear. The controller rejects "" with
	// -1001 "Invalid Dhcp Guarding IP", and reports "no server" as an absent
	// key, so a clear is expressed by omitting the key (the controller
	// replaces the whole dhcpGuard object).
	if g.DhcpSvr1 != nil && *g.DhcpSvr1 != "" {
		out["dhcpSvr1"] = *g.DhcpSvr1
	}
	if g.DhcpSvr2 != nil && *g.DhcpSvr2 != "" {
		out["dhcpSvr2"] = *g.DhcpSvr2
	}
	return json.Marshal(out)
}

// UnmarshalJSON splits the object into managed fields and Extra.
func (g *NetworkDhcpGuard) UnmarshalJSON(data []byte) error {
	raw, err := decodeRawObject(data)
	if err != nil {
		return err
	}
	*g = NetworkDhcpGuard{}
	for k, v := range raw {
		switch k {
		case "enable":
			b, _ := v.(bool)
			g.Enable = b
		case "dhcpSvr1":
			if str, ok := v.(string); ok {
				g.DhcpSvr1 = &str
			}
		case "dhcpSvr2":
			if str, ok := v.(string); ok {
				g.DhcpSvr2 = &str
			}
		default:
			if g.Extra == nil {
				g.Extra = map[string]any{}
			}
			g.Extra[k] = v
		}
	}
	return nil
}

// overlayNetworkDhcpGuard overlays plan onto current: plan's managed fields
// win, servers the plan leaves nil fall back to current, and Extra keys are
// merged (plan wins on conflict).
func overlayNetworkDhcpGuard(current *NetworkDhcpGuard, plan NetworkDhcpGuard) NetworkDhcpGuard {
	merged := plan
	merged.Extra = map[string]any{}
	if current != nil {
		for k, v := range current.Extra {
			merged.Extra[k] = v
		}
		if merged.DhcpSvr1 == nil {
			merged.DhcpSvr1 = current.DhcpSvr1
		}
		if merged.DhcpSvr2 == nil {
			merged.DhcpSvr2 = current.DhcpSvr2
		}
	}
	for k, v := range plan.Extra {
		merged.Extra[k] = v
	}
	return merged
}

// decodeRawObject decodes a JSON object preserving number precision.
func decodeRawObject(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// deepMergeMaps overlays src onto dst in place: objects present on both
// sides merge key by key, everything else (scalars, arrays, type changes) is
// replaced by src. Keys only in dst survive, which is the point: the
// controller replaces nested objects on PATCH, so unmodeled fields must be
// carried through by us.
func deepMergeMaps(dst, src map[string]any) {
	for k, sv := range src {
		sm, sIsMap := sv.(map[string]any)
		dm, dIsMap := dst[k].(map[string]any)
		if sIsMap && dIsMap {
			deepMergeMaps(dm, sm)
			continue
		}
		dst[k] = sv
	}
}

// errDhcpGuardNoServer is returned instead of applying a config that would
// make the controller drop every DHCP reply on the VLAN.
const errDhcpGuardNoServer = "DHCP is blocked on this VLAN because the DHCP guard allow-list is empty: " +
	"set dhcp_guard_server_primary to the DHCP server's IP, or set dhcp_guard_enable = false"

// checkDhcpGuardAllowList rejects an enabled guard with no primary server.
func checkDhcpGuardAllowList(g NetworkDhcpGuard) error {
	if g.Enable && (g.DhcpSvr1 == nil || *g.DhcpSvr1 == "") {
		return fmt.Errorf("%s", errDhcpGuardNoServer)
	}
	return nil
}

// Network represents a LAN network / VLAN configuration.
type Network struct {
	ID              string        `json:"id,omitempty"`
	Name            string        `json:"name"`
	Purpose         string        `json:"purpose,omitempty"`
	Vlan            int           `json:"vlan"`
	GatewaySubnet   string        `json:"gatewaySubnet,omitempty"`
	DHCPSettings    *DHCPSettings `json:"dhcpSettings,omitempty"`
	Isolation       bool          `json:"isolation"`
	IGMPSnoopEnable bool          `json:"igmpSnoopEnable"`

	// InterfaceIds binds the network to one or more gateway LAN interfaces.
	// Required by the controller for purpose=interface networks once a
	// gateway is adopted; absence triggers API error -33515.
	InterfaceIds []string `json:"interfaceIds,omitempty"`

	// Application is the network application type (controller-internal
	// classification, e.g. 0=lan, 1=guest). Defaults to 0 — change with
	// caution.
	Application int `json:"application"`
	// VlanType is the VLAN type variant: 0=standard, others reserved for
	// voice / IPTV / etc.
	VlanType int `json:"vlanType"`

	// FastLeaveEnable enables IGMP fast-leave on this network. Distinct
	// from the port_profile field of the same name — this is L3 / network-
	// scoped, the port_profile field is L2 / port-scoped.
	FastLeaveEnable bool `json:"fastLeaveEnable"`
	// MldSnoopEnable enables MLD snooping (IPv6 multicast) on this network.
	MldSnoopEnable bool `json:"mldSnoopEnable"`

	// DHCP guard nested toggles. Both unconditionally serialized so the
	// controller never sees a missing key.
	DhcpV6Guard       *DhcpGuardSettings `json:"dhcpv6Guard,omitempty"`
	DhcpGuard         *NetworkDhcpGuard  `json:"dhcpGuard,omitempty"`
	DhcpL2RelayEnable bool               `json:"dhcpL2RelayEnable"`

	// Feature toggles
	Portal             bool `json:"portal"`
	AccessControlRule  bool `json:"accessControlRule"`
	RateLimit          bool `json:"rateLimit"`
	ArpDetectionEnable bool `json:"arpDetectionEnable"`

	// Gateway binding — surfaced from the /api/v2 GET so the read-merge in
	// UpdateInterfaceNetwork can echo them back to the openapi/v1 /check
	// endpoint, which rejects the body with "-1001: must not be null" if
	// any field it knows about is absent.
	DeviceMac  string `json:"deviceMac,omitempty"`
	DeviceType int    `json:"deviceType,omitempty"`

	// Misc per-network toggles populated by /api/v2 GET. Captured for
	// read-merge fidelity; provider does not model them as inputs yet.
	UpnpLanEnable  bool `json:"upnpLanEnable"`
	QosQueueEnable bool `json:"qosQueueEnable"`
	ExistMultiVlan bool `json:"existMultiVlan"`

	// LanNetworkIPv6Config is the IPv6 settings block. Pointer so we can
	// distinguish controller-supplied (present) from absent.
	LanNetworkIPv6Config *LanNetworkIPv6Config `json:"lanNetworkIpv6Config,omitempty"`

	// Computed read-back fields the openapi/v1 /check endpoint expects
	// echoed back verbatim. The controller derives them from the network's
	// IP plan; sending zeros — or omitting them — triggers -1001.
	TotalIpNum    int `json:"totalIpNum,omitempty"`
	DhcpServerNum int `json:"dhcpServerNum,omitempty"`
}

// guardOrNil is nil-safe access to the DHCPv4 guard of a possibly nil network.
func (n *Network) guardOrNil() *NetworkDhcpGuard {
	if n == nil {
		return nil
	}
	return n.DhcpGuard
}

// WlanGroup represents a wireless LAN group.
type WlanGroup struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Clone   bool   `json:"clone"`
	Primary bool   `json:"primary"`
	Site    string `json:"site,omitempty"`
}

// WlanGroupCreateRequest is the payload for POST /setting/wlans.
type WlanGroupCreateRequest struct {
	Name  string `json:"name"`
	Clone bool   `json:"clone"`
}

// WlanGroupCreateResult is the response from POST /setting/wlans.
type WlanGroupCreateResult struct {
	WlanID string `json:"wlanId"`
}

// WlanGroupUpdateRequest is the payload for PATCH /setting/wlans/{id}.
type WlanGroupUpdateRequest struct {
	Name string `json:"name"`
}

// WirelessNetwork represents an SSID/WLAN configuration.
type WirelessNetwork struct {
	ID                 string       `json:"id,omitempty"`
	Name               string       `json:"name"`
	WlanID             string       `json:"wlanId,omitempty"`
	Band               int          `json:"band"`
	GuestNetEnable     bool         `json:"guestNetEnable"`
	Security           int          `json:"security"`
	Broadcast          bool         `json:"broadcast"`
	PSKSetting         *PSKSetting  `json:"pskSetting,omitempty"`
	VlanSetting        *VlanSetting `json:"vlanSetting,omitempty"`
	Enable11r          bool         `json:"enable11r"`
	PmfMode            int          `json:"pmfMode"`
	WlanScheduleEnable bool         `json:"wlanScheduleEnable"`
	MacFilterEnable    bool         `json:"macFilterEnable"`
	RateLimit          *RateLimit   `json:"rateLimit"`

	// Additional fields required by the API for create
	RateAndBeaconCtrl *RateAndBeaconCtrl `json:"rateAndBeaconCtrl,omitempty"`
	MultiCastSetting  *MultiCastSetting  `json:"multiCastSetting,omitempty"`
	SSIDRateLimit     *RateLimit         `json:"ssidRateLimit,omitempty"`
	MloEnable         bool               `json:"mloEnable"`
	ProhibitWifiShare bool               `json:"prohibitWifiShare"`

	// Store raw JSON for PATCH operations (full object required)
	RawJSON map[string]interface{} `json:"-"`
}

// PSKSetting holds WPA pre-shared key settings.
type PSKSetting struct {
	VersionPsk        int    `json:"versionPsk"`
	EncryptionPsk     int    `json:"encryptionPsk"`
	GikRekeyPskEnable bool   `json:"gikRekeyPskEnable"`
	SecurityKey       string `json:"securityKey"`
}

// VlanSetting holds VLAN configuration for an SSID.
type VlanSetting struct {
	Mode           int           `json:"mode"`
	CustomConfig   *CustomConfig `json:"customConfig,omitempty"`
	CurrentVlanId  int           `json:"currentVlanId,omitempty"`
	CurrentVlanIds string        `json:"currentVlanIds,omitempty"`
}

// CustomConfig holds custom VLAN configuration for an SSID.
type CustomConfig struct {
	CustomMode        int              `json:"customMode"`
	LanNetworkID      string           `json:"lanNetworkId,omitempty"`
	LanNetworkVlanIds map[string][]int `json:"lanNetworkVlanIds,omitempty"`
	BridgeVlan        int              `json:"bridgeVlan,omitempty"`
}

// RateLimit holds rate limiting configuration.
type RateLimit struct {
	RateLimitID     string `json:"rateLimitId,omitempty"`
	DownLimitEnable bool   `json:"downLimitEnable"`
	UpLimitEnable   bool   `json:"upLimitEnable"`
}

// RateAndBeaconCtrl holds rate and beacon control settings for an SSID.
type RateAndBeaconCtrl struct {
	Rate2gCtrlEnable          bool `json:"rate2gCtrlEnable"`
	Rate5gCtrlEnable          bool `json:"rate5gCtrlEnable"`
	ManageRateControl2gEnable bool `json:"manageRateControl2gEnable"`
	ManageRateControl5gEnable bool `json:"manageRateControl5gEnable"`
	Rate6gCtrlEnable          bool `json:"rate6gCtrlEnable"`
}

// MultiCastSetting holds multicast configuration for an SSID.
type MultiCastSetting struct {
	MultiCastEnable bool `json:"multiCastEnable"`
	ChannelUtil     int  `json:"channelUtil"`
	ArpCastEnable   bool `json:"arpCastEnable"`
	Ipv6CastEnable  bool `json:"ipv6CastEnable"`
	FilterEnable    bool `json:"filterEnable"`
}

// PortProfile represents a switch port profile.
type PortProfile struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name"`
	// VlanConfigEnable is false when the controller manages VLAN via the new
	// UI (openapi surface). When false, UpdateSwitchPortV2 must derive VLAN
	// settings from the profile rather than relying on the controller default.
	VlanConfigEnable bool `json:"vlanConfigEnable"`
	// NetworkTagsSetting mirrors the openapi field of the same name.
	// 2 = untagged-from-native; used with NativeNetworkID by the controller.
	NetworkTagsSetting            int                  `json:"networkTagsSetting"`
	NativeNetworkID               string               `json:"nativeNetworkId,omitempty"`
	TagNetworkIDs                 []string             `json:"tagNetworkIds"`
	UntagNetworkIDs               []string             `json:"untagNetworkIds,omitempty"`
	POE                           int                  `json:"poe"`
	Dot1x                         int                  `json:"dot1x"`
	PortIsolationEnable           bool                 `json:"portIsolationEnable"`
	LLDPMedEnable                 bool                 `json:"lldpMedEnable"`
	TopoNotifyEnable              bool                 `json:"topoNotifyEnable"`
	SpanningTreeEnable            bool                 `json:"spanningTreeEnable"`
	LoopbackDetectEnable          bool                 `json:"loopbackDetectEnable"`
	Type                          int                  `json:"type,omitempty"`
	BandWidthCtrlType             int                  `json:"bandWidthCtrlType"`
	EeeEnable                     bool                 `json:"eeeEnable"`
	FlowControlEnable             bool                 `json:"flowControlEnable"`
	FastLeaveEnable               bool                 `json:"fastLeaveEnable"`
	LoopbackDetectVlanBasedEnable bool                 `json:"loopbackDetectVlanBasedEnable"`
	IgmpFastLeaveEnable           bool                 `json:"igmpFastLeaveEnable"`
	MldFastLeaveEnable            bool                 `json:"mldFastLeaveEnable"`
	Dot1pPriority                 int                  `json:"dot1pPriority"`
	TrustMode                     int                  `json:"trustMode"`
	SpanningTreeSetting           *SpanningTreeSetting `json:"spanningTreeSetting"`
	DhcpL2RelaySettings           *DhcpL2RelaySettings `json:"dhcpL2RelaySettings"`
}

// SpanningTreeSetting holds STP settings for a port profile.
type SpanningTreeSetting struct {
	Priority    int  `json:"priority"`
	ExtPathCost int  `json:"extPathCost"`
	IntPathCost int  `json:"intPathCost"`
	EdgePort    bool `json:"edgePort"`
	P2pLink     int  `json:"p2pLink"`
	Mcheck      bool `json:"mcheck"`
	LoopProtect bool `json:"loopProtect"`
	RootProtect bool `json:"rootProtect"`
	TcGuard     bool `json:"tcGuard"`
	BpduProtect bool `json:"bpduProtect"`
	BpduFilter  bool `json:"bpduFilter"`
	BpduForward bool `json:"bpduForward"`
}

// DhcpL2RelaySettings holds DHCP L2 relay settings for a port profile.
type DhcpL2RelaySettings struct {
	Enable bool `json:"enable"`
}

// PortProfileV2 is the body shape the v6 controller expects on
// PATCH /openapi/v2/{omadacId}/sites/{siteId}/lan-profiles/{id}.
//
// Modelled byte-for-byte from the live UI capture saved at
// dist/probe-openapi-v2-port-profile/00-patch.body.json. The legacy
// /api/v2/setting/lan/profiles/{id} PATCH path returns errorCode -33854
// ("The VLAN configuration for this profile has been disabled in the
// new UI") once the controller marks a profile as managed by the v6 UI.
// The openapi/v2 path is the only way to mutate tagNetworkIds /
// untagNetworkIds / nativeNetworkId on those profiles.
//
// IMPORTANT: vlanConfigEnable MUST be true on every PATCH. The -33854
// error literally means the controller has flipped vlanConfigEnable to
// false; setting it back to true is the unlock that lets VLAN edits land.
//
// Fields without omitempty are intentional — the controller is strict
// about a complete body. Send the full read-back overlaid with the
// caller's three TF-controlled fields (tag/untag/native).
type PortProfileV2 struct {
	ID                            string                    `json:"id"`
	Name                          string                    `json:"name"`
	POE                           int                       `json:"poe"`
	Dot1x                         int                       `json:"dot1x"`
	PortIsolationEnable           bool                      `json:"portIsolationEnable"`
	SpanningTreeEnable            bool                      `json:"spanningTreeEnable"`
	LoopbackDetectVlanBasedEnable bool                      `json:"loopbackDetectVlanBasedEnable"`
	LldpMedEnable                 bool                      `json:"lldpMedEnable"`
	FlowControlEnable             bool                      `json:"flowControlEnable"`
	EeeEnable                     bool                      `json:"eeeEnable"`
	IgmpFastLeaveEnable           bool                      `json:"igmpFastLeaveEnable"`
	MldFastLeaveEnable            bool                      `json:"mldFastLeaveEnable"`
	FastLeaveEnable               bool                      `json:"fastLeaveEnable"`
	SupportESEnable               bool                      `json:"supportESEnable"`
	BandWidthCtrlType             int                       `json:"bandWidthCtrlType"`
	VlanConfigEnable              bool                      `json:"vlanConfigEnable"` // MUST be true; unlocks -33854
	NativeNetworkID               string                    `json:"nativeNetworkId"`
	UntagNetworkIDs               []string                  `json:"untagNetworkIds"`
	TagNetworkIDs                 []string                  `json:"tagNetworkIds"`
	ESEnableTaggedNetworkIDs      []string                  `json:"esEnableTaggedNetworkIds"`
	NetworkTagsSetting            int                       `json:"networkTagsSetting"`
	VoiceNetworkEnable            bool                      `json:"voiceNetworkEnable"`
	VoiceDscpEnable               bool                      `json:"voiceDscpEnable"`
	InstanceEnable                bool                      `json:"instanceEnable"`
	Instances                     []interface{}             `json:"instances"`
	Flag                          int                       `json:"flag"`
	ProhibitModify                bool                      `json:"prohibitModify"`
	TopoNotifyEnable              bool                      `json:"topoNotifyEnable"`
	LoopbackDetectEnable          bool                      `json:"loopbackDetectEnable"`
	Type                          int                       `json:"type"`
	Resource                      int                       `json:"resource"`
	DhcpL2RelaySettings           DhcpGuardSettings         `json:"dhcpL2RelaySettings"`
	SpanningTreeSetting           PortProfileSpanningTreeV2 `json:"spanningTreeSetting"`
}

// PortProfileSpanningTreeV2 is the openapi/v2 STP block. Differs from the
// legacy SpanningTreeSetting: the v2 body does NOT include mcheck and
// adds instanceEnable.
type PortProfileSpanningTreeV2 struct {
	Priority       int  `json:"priority"`
	ExtPathCost    int  `json:"extPathCost"`
	IntPathCost    int  `json:"intPathCost"`
	EdgePort       bool `json:"edgePort"`
	P2pLink        int  `json:"p2pLink"`
	LoopProtect    bool `json:"loopProtect"`
	RootProtect    bool `json:"rootProtect"`
	TcGuard        bool `json:"tcGuard"`
	BpduProtect    bool `json:"bpduProtect"`
	BpduFilter     bool `json:"bpduFilter"`
	BpduForward    bool `json:"bpduForward"`
	InstanceEnable bool `json:"instanceEnable"`
}

// NewClient creates a new Omada API client.
func NewClient(baseURL, username, password string, skipTLSVerify bool) (*Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, fmt.Errorf("creating cookie jar: %w", err)
	}

	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: skipTLSVerify,
		},
	}

	httpClient := &http.Client{
		Jar:       jar,
		Transport: transport,
		Timeout:   30 * time.Second,
	}

	// Normalize base URL
	baseURL = strings.TrimRight(baseURL, "/")

	c := &Client{
		baseURL:    baseURL,
		username:   username,
		password:   password,
		httpClient: httpClient,
	}

	// Authentication is deferred until the first API request. NewClient only
	// validates basic structural inputs (cookie jar, transport, URL trim).
	// The controller info + login round-trip happens inside ensureAuth, gated
	// by the first call to doSiteRequest / doGlobalRequest.
	//
	// This lets terraform plan / validate succeed against configs whose
	// resources resolve to count=0 or empty for_each without requiring live
	// controller credentials.

	return c, nil
}

// getControllerInfo fetches the controller ID from /api/info.
func (c *Client) getControllerInfo(ctx context.Context) error {
	url := fmt.Sprintf("%s/api/info", c.baseURL)

	resp, err := c.httpClient.Get(url)
	if err != nil {
		return fmt.Errorf("GET %s: %w", url, err)
	}
	defer resp.Body.Close()

	var apiResp APIResponse
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return fmt.Errorf("decoding response: %w", err)
	}
	if apiResp.ErrorCode != 0 {
		return fmt.Errorf("API error %d: %s", apiResp.ErrorCode, apiResp.Msg)
	}

	var info ControllerInfo
	if err := json.Unmarshal(apiResp.Result, &info); err != nil {
		return fmt.Errorf("decoding controller info: %w", err)
	}

	c.omadacID = info.OmadacID
	return nil
}

// login authenticates with the controller and stores the CSRF token.
func (c *Client) login(ctx context.Context) error {
	url := fmt.Sprintf("%s/%s/api/v2/login", c.baseURL, c.omadacID)

	body := map[string]string{
		"username": c.username,
		"password": c.password,
	}
	jsonBody, _ := json.Marshal(body)

	resp, err := c.httpClient.Post(url, "application/json", bytes.NewReader(jsonBody))
	if err != nil {
		return fmt.Errorf("POST %s: %w", url, err)
	}
	defer resp.Body.Close()

	var apiResp APIResponse
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return fmt.Errorf("decoding response: %w", err)
	}
	if apiResp.ErrorCode != 0 {
		return fmt.Errorf("login failed (code %d): %s", apiResp.ErrorCode, apiResp.Msg)
	}

	var loginResult LoginResult
	if err := json.Unmarshal(apiResp.Result, &loginResult); err != nil {
		return fmt.Errorf("decoding login result: %w", err)
	}

	c.token = loginResult.Token
	return nil
}

// ensureAuth lazily authenticates with the controller. It is safe to call
// multiple times — subsequent calls become no-ops once omadacID and token are
// populated. Called at the top of every site-scoped and global-scoped request
// helper to keep authentication deferred until first real use.
func (c *Client) ensureAuth(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.omadacID == "" {
		if err := c.getControllerInfo(ctx); err != nil {
			return fmt.Errorf("getting controller info: %w", err)
		}
	}
	if c.token == "" {
		if err := c.login(ctx); err != nil {
			return fmt.Errorf("logging in: %w", err)
		}
	}
	return nil
}

// reAuth forces re-authentication.
func (c *Client) reAuth(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.token = ""
	return c.login(ctx)
}

// globalURL builds a URL for non-site-scoped endpoints.
func (c *Client) globalURL(path string) string {
	return fmt.Sprintf("%s/%s/api/v2%s?token=%s", c.baseURL, c.omadacID, path, c.token)
}

// siteURL builds a URL for site-scoped endpoints.
func (c *Client) siteURL(siteID, path string) string {
	return fmt.Sprintf("%s/%s/api/v2/sites/%s%s?token=%s", c.baseURL, c.omadacID, siteID, path, c.token)
}

// doSiteRequest performs a site-scoped API request. Lazily authenticates on
// first call.
func (c *Client) doSiteRequest(ctx context.Context, siteID, method, path string, body interface{}) (*APIResponse, error) {
	if err := c.ensureAuth(ctx); err != nil {
		return nil, err
	}
	url := c.siteURL(siteID, path)
	return c.doRequest(ctx, method, url, body)
}

// doSiteRequestWithParams is like doSiteRequest but appends extra query
// params. Lazily authenticates on first call.
func (c *Client) doSiteRequestWithParams(ctx context.Context, siteID, method, path, extraParams string, body interface{}) (*APIResponse, error) {
	if err := c.ensureAuth(ctx); err != nil {
		return nil, err
	}
	url := c.siteURL(siteID, path) + extraParams
	return c.doRequest(ctx, method, url, body)
}

// doGlobalRequest performs a non-site-scoped API request (e.g., /sites,
// /idps, /extendUserGroups). Lazily authenticates on first call. Use this
// instead of building a URL with c.globalURL() and calling c.doRequest()
// directly — the latter pattern bypasses lazy auth and will see empty token
// on first invocation.
func (c *Client) doGlobalRequest(ctx context.Context, method, path, extraParams string, body interface{}) (*APIResponse, error) {
	if err := c.ensureAuth(ctx); err != nil {
		return nil, err
	}
	url := c.globalURL(path) + extraParams
	return c.doRequest(ctx, method, url, body)
}

// doRequest performs an HTTP request with authentication headers and retry on session expiry.
func (c *Client) doRequest(ctx context.Context, method, url string, body interface{}) (*APIResponse, error) {
	return c.doRequestWithRetry(ctx, method, url, body, true)
}

func (c *Client) doRequestWithRetry(ctx context.Context, method, url string, body interface{}, retry bool) (*APIResponse, error) {
	var bodyReader io.Reader
	if body != nil {
		jsonBody, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshaling request body: %w", err)
		}
		bodyReader = bytes.NewReader(jsonBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Csrf-Token", c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, url, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}

	var apiResp APIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return nil, fmt.Errorf("decoding response (status %d, body: %s): %w", resp.StatusCode, string(respBody), err)
	}

	// Session expired — re-auth and retry once
	if apiResp.ErrorCode == -1 && retry {
		if err := c.reAuth(ctx); err != nil {
			return nil, fmt.Errorf("re-authentication failed: %w", err)
		}
		// Rebuild URL with new token
		url = strings.Replace(url, "&token="+c.token, "&token="+c.token, 1)
		return c.doRequestWithRetry(ctx, method, url, body, false)
	}

	if apiResp.ErrorCode != 0 {
		return &apiResp, fmt.Errorf("API error %d: %s", apiResp.ErrorCode, apiResp.Msg)
	}

	return &apiResp, nil
}

// decodePaginatedData decodes paginated list data from an API response.
func decodePaginatedData(result json.RawMessage, target interface{}) error {
	var paginated PaginatedResult
	if err := json.Unmarshal(result, &paginated); err != nil {
		// Try direct array decode (some endpoints don't paginate)
		return json.Unmarshal(result, target)
	}
	if paginated.Data == nil {
		return json.Unmarshal(result, target)
	}
	return json.Unmarshal(paginated.Data, target)
}

// isEmptyResult returns true if the API response result is empty, null, or
// contains only whitespace. The Omada 6.x API sometimes returns an empty
// result body on successful PATCH operations.
func isEmptyResult(result json.RawMessage) bool {
	if len(result) == 0 {
		return true
	}
	trimmed := strings.TrimSpace(string(result))
	return trimmed == "" || trimmed == "null" || trimmed == "{}" || trimmed == "\"\"" || trimmed == "[]"
}

// isAgileSeriesError returns true if the API error indicates the switch requires
// the Agile Series (/es/) path (error code -39742).
func isAgileSeriesError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "-39742")
}

// GetOmadacID returns the controller ID.
func (c *Client) GetOmadacID() string { return c.omadacID }

// ResolveSiteID looks up a site ID by name. Returns the ID if the input
// already matches a site ID directly.
func (c *Client) ResolveSiteID(ctx context.Context, nameOrID string) (string, error) {
	sites, err := c.ListSites(ctx)
	if err != nil {
		return "", err
	}
	for _, s := range sites {
		if strings.EqualFold(s.Name, nameOrID) || s.ID == nameOrID {
			return s.ID, nil
		}
	}
	return "", fmt.Errorf("site %q not found", nameOrID)
}

// --- Sites ---

// ListSites returns all sites from the controller.
func (c *Client) ListSites(ctx context.Context) ([]Site, error) {
	resp, err := c.doGlobalRequest(ctx, http.MethodGet, "/sites", "&currentPage=1&currentPageSize=100", nil)
	if err != nil {
		return nil, err
	}
	var sites []Site
	if err := decodePaginatedData(resp.Result, &sites); err != nil {
		return nil, fmt.Errorf("decoding sites: %w", err)
	}
	return sites, nil
}

// GetSite returns a single site by ID via GET /api/v2/sites/{siteId}.
func (c *Client) GetSite(ctx context.Context, siteID string) (*Site, error) {
	resp, err := c.doGlobalRequest(ctx, http.MethodGet, fmt.Sprintf("/sites/%s", siteID), "", nil)
	if err != nil {
		return nil, err
	}
	var site Site
	if err := json.Unmarshal(resp.Result, &site); err != nil {
		return nil, fmt.Errorf("decoding site: %w", err)
	}
	return &site, nil
}

// CreateSite creates a new site via POST /api/v2/sites.
func (c *Client) CreateSite(ctx context.Context, req *SiteCreateRequest) (string, error) {
	resp, err := c.doGlobalRequest(ctx, http.MethodPost, "/sites", "", req)
	if err != nil {
		return "", err
	}
	var result SiteCreateResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		return "", fmt.Errorf("decoding create site result: %w", err)
	}
	return result.SiteID, nil
}

// UpdateSite updates a site's name, region, timezone, and scenario via PATCH /sites/{id}/setting.
func (c *Client) UpdateSite(ctx context.Context, siteID string, fields *SiteSettingFields) error {
	payload := &SiteSettingUpdate{Site: fields}
	_, err := c.doSiteRequest(ctx, siteID, http.MethodPatch, "/setting", payload)
	return err
}

// DeleteSite deletes a site via DELETE /api/v2/sites/{siteId}.
func (c *Client) DeleteSite(ctx context.Context, siteID string) error {
	_, err := c.doGlobalRequest(ctx, http.MethodDelete, fmt.Sprintf("/sites/%s", siteID), "", nil)
	return err
}

// --- Networks ---

// ListNetworks returns all LAN networks for the given site.
func (c *Client) ListNetworks(ctx context.Context, siteID string) ([]Network, error) {
	resp, err := c.doSiteRequestWithParams(ctx, siteID, http.MethodGet, "/setting/lan/networks", "&currentPage=1&currentPageSize=100", nil)
	if err != nil {
		return nil, err
	}
	var networks []Network
	if err := decodePaginatedData(resp.Result, &networks); err != nil {
		return nil, fmt.Errorf("decoding networks: %w", err)
	}
	return networks, nil
}

// GetNetwork returns a network by ID.
func (c *Client) GetNetwork(ctx context.Context, siteID, networkID string) (*Network, error) {
	networks, err := c.ListNetworks(ctx, siteID)
	if err != nil {
		return nil, err
	}
	for _, n := range networks {
		if n.ID == networkID {
			return &n, nil
		}
	}
	return nil, fmt.Errorf("network %q not found", networkID)
}

// getNetworkRaw returns the network as untyped JSON so callers can carry
// through fields the typed Network does not model.
func (c *Client) getNetworkRaw(ctx context.Context, siteID, networkID string) (map[string]any, error) {
	resp, err := c.doSiteRequestWithParams(ctx, siteID, http.MethodGet, "/setting/lan/networks", "&currentPage=1&currentPageSize=100", nil)
	if err != nil {
		return nil, err
	}
	var items []json.RawMessage
	if err := decodePaginatedData(resp.Result, &items); err != nil {
		return nil, fmt.Errorf("decoding networks: %w", err)
	}
	for _, item := range items {
		m, err := decodeRawObject(item)
		if err != nil {
			return nil, fmt.Errorf("decoding network: %w", err)
		}
		if id, _ := m["id"].(string); id == networkID {
			return m, nil
		}
	}
	return nil, fmt.Errorf("network %q not found", networkID)
}

// CreateNetwork creates a new LAN network, or adopts an existing one with the
// same name (the controller auto-creates a "Default" network on site creation).
// InterfaceNetworkCreateRequest is the body for POST
// /openapi/v1/{omadacId}/sites/{siteId}/networks/confirm — the v6 endpoint
// that creates `purpose=interface` (L3) networks with the gateway as DHCP
// server. The legacy /api/v2/setting/lan/networks POST cannot create
// interface-purpose networks; it silently strips gatewaySubnet/dhcpSettings.
//
// Discovered via browser dev tools on OC200 v6 UI. Key fields:
//   - DeviceConfig wraps deviceList + tagIds (NOT at top level)
//   - LanNetwork carries the network parameters (gateway, DHCP, etc.)
//   - No "purpose" field — the endpoint implicitly creates interface networks
type InterfaceNetworkCreateRequest struct {
	DeviceConfig InterfaceDeviceConfig `json:"deviceConfig"`
	LanNetwork   InterfaceLanNetwork   `json:"lanNetwork"`
}

// InterfaceDeviceConfig holds device-level settings + the device list with
// gateway MAC and port selections.
type InterfaceDeviceConfig struct {
	PortIsolationEnable bool                   `json:"portIsolationEnable"`
	FlowControlEnable   bool                   `json:"flowControlEnable"`
	DeviceList          []InterfaceDeviceEntry `json:"deviceList"`
	TagIDs              []string               `json:"tagIds"`
}

// InterfaceDeviceEntry describes the gateway and the ports the new network
// will be tagged on. `Type` is 1 for gateway devices.
type InterfaceDeviceEntry struct {
	Mac   string   `json:"mac"`
	Type  int      `json:"type"`
	Ports []string `json:"ports"`
	Lags  []string `json:"lags"`
}

// InterfaceLanNetwork carries the L3 network parameters.
//
// IMPORTANT for the update path: the OC200 v6 UI populates ID, Application,
// FastLeaveEnable, ExistMultiVlan, TotalIpNum, DhcpServerNum, and the
// integer IPRangeStart/IPRangeEnd inside dhcpSettings in every /param-check,
// /check, and /confirm body. Omitting any of them makes the
// controller respond with "API error -1001: must not be null" (no field
// name). UpdateInterfaceNetwork uses a read-merge strategy
// (mergeInterfaceLanNetwork): fetch the current Network via
// /api/v2 GET, overlay the user-controllable fields from the plan,
// and submit. Read-back fields ride through unchanged so the
// controller always sees what it sent us. Hard-coding defaults proved
// fragile across controller versions.
type InterfaceLanNetwork struct {
	ID                   string                 `json:"id,omitempty"`
	Name                 string                 `json:"name"`
	DeviceMac            string                 `json:"deviceMac"`
	DeviceType           int                    `json:"deviceType"`
	VlanType             int                    `json:"vlanType"`
	Vlan                 int                    `json:"vlan"`
	GatewaySubnet        string                 `json:"gatewaySubnet"`
	DHCPSettings         *InterfaceDHCPSettings `json:"dhcpSettings,omitempty"`
	UpnpLanEnable        bool                   `json:"upnpLanEnable"`
	IGMPSnoopEnable      bool                   `json:"igmpSnoopEnable"`
	DhcpGuard            NetworkDhcpGuard       `json:"dhcpGuard"`
	DhcpV6Guard          DhcpGuardSettings      `json:"dhcpv6Guard"`
	LanNetworkIPv6Config LanNetworkIPv6Config   `json:"lanNetworkIpv6Config"`
	QosQueueEnable       bool                   `json:"qosQueueEnable"`
	Isolation            bool                   `json:"isolation"`
	MldSnoopEnable       bool                   `json:"mldSnoopEnable"`
	ArpDetectionEnable   bool                   `json:"arpDetectionEnable"`
	DhcpL2RelayEnable    bool                   `json:"dhcpL2RelayEnable"`
	// Application is the network "application" classifier (0 = LAN, per the
	// OC200 UI capture). Always emitted; the /check endpoint treats the
	// missing field as null and rejects with -1001.
	Application int `json:"application"`
	// FastLeaveEnable mirrors the UI default (false on a standard LAN).
	FastLeaveEnable bool `json:"fastLeaveEnable"`
	// ExistMultiVlan mirrors the UI default (false unless the network has
	// secondary VLANs attached, which the provider does not model yet).
	ExistMultiVlan bool `json:"existMultiVlan"`
	// TotalIpNum / DhcpServerNum are controller-computed read-back fields
	// the /check endpoint expects to see echoed in the update body. Carried
	// through via the read-merge in UpdateInterfaceNetwork. omitempty on
	// CREATE because the controller derives them; on UPDATE we must echo
	// whatever the controller currently reports.
	TotalIpNum    int `json:"totalIpNum,omitempty"`
	DhcpServerNum int `json:"dhcpServerNum,omitempty"`
}

// InterfaceDHCPSettings is the openapi/v1 DHCP shape — uses ipRangePool
// (array) instead of ipaddrStart/ipaddrEnd, and adds gatewayMode + options.
//
// IMPORTANT: openapi/v1 uses different JSON tags than the legacy /api/v2
// DHCPSettings struct. Per the OC200 UI capture for /networks/{id}/check
// and /networks/{id}/confirm, the wire format is:
//
//   - "dhcpns"       — source flag: "auto" | "manual" (was dhcpns1/dhcpns2
//     in legacy, conflated; openapi/v1 keeps the source distinct)
//   - "priDns"       — primary DNS handed out to clients
//   - "sndDns"        — secondary DNS
//
// Source of truth: internal/client/testdata/network_confirm_dhcp_manual_dns.json,
// captured from the controller UI's PUT .../networks/{id}/confirm.
//
// Sending the legacy dhcpns1/dhcpns2 tags here makes the controller silently
// treat the request as "DNS source unchanged" and ignore the overrides.
type InterfaceDHCPSettings struct {
	Enable      bool          `json:"enable"`
	IPRangePool []DhcpIPRange `json:"ipRangePool"`
	// Dhcpns is the DNS source flag: "auto" (inherit gateway DNS) or
	// "manual" (use PriDns / SecondaryDns). Without this field, the
	// controller treats DNS-override fields as "unchanged".
	Dhcpns string `json:"dhcpns,omitempty"`
	// PriDns / SecondaryDns are the per-network DNS servers (DHCP option 6).
	// Only meaningful when Dhcpns == "manual". omitempty keeps the
	// controller in "auto" gateway-DNS mode when unset.
	PriDns       string        `json:"priDns,omitempty"`
	SecondaryDns string        `json:"sndDns,omitempty"`
	LeaseTime    int           `json:"leasetime"`
	GatewayMode  string        `json:"gatewayMode"`
	Options      []interface{} `json:"options"`
	// IPRangeStart / IPRangeEnd are the uint32 IP encodings the controller
	// computes from IPRangePool and echoes back on /api/v2 GET (e.g.
	// "ipRangeStart": 168440320 → 10.10.60.0). The openapi/v1 /check
	// endpoint on UPDATE expects them present in the body — omitting them
	// triggers "-1001: must not be null". omitempty so CREATE bodies
	// (which do not have them yet) keep working.
	IPRangeStart int64 `json:"ipRangeStart,omitempty"`
	IPRangeEnd   int64 `json:"ipRangeEnd,omitempty"`
}

// LanNetworkIPv6Config — observed always sent as {proto:0, enable:0}
// (IPv6 disabled) on IPv4-only networks.
type LanNetworkIPv6Config struct {
	Proto  int `json:"proto"`
	Enable int `json:"enable"`
}

// InterfaceNetworkCreateResult is the response from POST /networks/confirm.
type InterfaceNetworkCreateResult struct {
	NetworkIDList []string `json:"networkIdList"`
}

// CreateInterfaceNetwork creates an L3 (purpose=interface) network via the
// openapi/v1 endpoint and returns the created Network read back via the
// legacy /api/v2 list endpoint (openapi/v1 list returns -1600).
//
// The openapi/v1 endpoint requires extra request headers:
//   - Csrf-Token (same as legacy)
//   - Omada-Request-Source: web-local (REQUIRED — without it, returns -44116)
//   - X-Requested-With: XMLHttpRequest
//
// And does NOT use the ?token= query param.
func (c *Client) CreateInterfaceNetwork(ctx context.Context, siteID string, req *InterfaceNetworkCreateRequest) (*Network, error) {
	if err := checkDhcpGuardAllowList(req.LanNetwork.DhcpGuard); err != nil {
		return nil, err
	}
	// Adopt pattern: check for an existing network with the same name.
	existing, err := c.ListNetworks(ctx, siteID)
	if err != nil {
		return nil, fmt.Errorf("listing networks for adopt check: %w", err)
	}
	for _, n := range existing {
		if n.Name == req.LanNetwork.Name {
			return &n, nil
		}
	}

	if err := c.ensureAuth(ctx); err != nil {
		return nil, err
	}

	// Serialize the openapi/v1 POST itself (not the auth bootstrap).
	// The controller's gateway-device provisioning path is serialized
	// server-side and does NOT queue — concurrent /networks/confirm calls
	// beyond ~5 in flight return errorCode -1 on the overflow. We hold a
	// dedicated mutex (createMu) so we do not deadlock against ensureAuth,
	// which takes c.mu above.
	c.createMu.Lock()
	defer c.createMu.Unlock()

	url := fmt.Sprintf("%s/openapi/v1/%s/sites/%s/networks/confirm", c.baseURL, c.omadacID, siteID)

	// Bounded retry on transient -1 ("General error") responses only.
	// The controller occasionally still returns -1 even when this POST is
	// serialized, because the underlying device-provision step is async on
	// the controller side. Other errors fail fast.
	backoffs := []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second}
	var resp *APIResponse
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		resp, lastErr = c.doOpenAPIRequest(ctx, http.MethodPost, url, req)
		if lastErr == nil {
			break
		}
		if resp == nil || resp.ErrorCode != -1 {
			return nil, lastErr
		}
		if attempt == 2 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoffs[attempt]):
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}

	var result InterfaceNetworkCreateResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		return nil, fmt.Errorf("decoding network create result (raw: %s): %w", string(resp.Result), err)
	}
	if len(result.NetworkIDList) == 0 {
		return nil, fmt.Errorf("network created but no ID in response: %s", string(resp.Result))
	}

	// Read back via the legacy /api/v2 list to get the full Network object
	// (openapi/v1 list returns -1600 "Unsupported request path").
	return c.GetNetwork(ctx, siteID, result.NetworkIDList[0])
}

// mergeInterfaceLanNetwork builds the openapi/v1 lanNetwork body by
// overlaying the user-controllable fields from `plan` onto the controller's
// current view of the network (`current`). Read-back / computed fields
// (Application, FastLeaveEnable, ExistMultiVlan, TotalIpNum, DhcpServerNum,
// plus the integer IPRangeStart/IPRangeEnd inside dhcpSettings) ride
// through from `current` so the /check endpoint sees exactly what it
// already knows about. The plan's DHCPSettings — when present — wins
// outright because the provider treats DHCP as a single user-controlled
// block (range pool + lease + DNS source). When the plan does NOT carry
// a DHCPSettings (e.g. dhcp_enabled=false), the current settings are
// translated to the openapi/v1 shape and reused.
//
// Important: this is the ONLY place that decides which fields are
// "user-controlled" vs "controller-managed". Adding a new user-facing
// attribute to the network resource means overlaying it here too.
func mergeInterfaceLanNetwork(current *Network, plan *InterfaceLanNetwork, networkID string) InterfaceLanNetwork {
	// The openapi/v1 dhcpGuard shape was never verified live, so this path
	// sends only enable/dhcpSvr1/dhcpSvr2 (Extra such as mode is dropped).
	// The legacy PATCH path keeps carrying Extra.
	guard := overlayNetworkDhcpGuard(current.guardOrNil(), plan.DhcpGuard)
	guard.Extra = nil

	merged := InterfaceLanNetwork{
		// id is REQUIRED in the body for /check and /confirm — URL alone
		// is not enough.
		ID: networkID,

		// User-controlled overlays from the plan.
		Name:                 plan.Name,
		DeviceMac:            plan.DeviceMac,
		DeviceType:           plan.DeviceType,
		VlanType:             plan.VlanType,
		Vlan:                 plan.Vlan,
		GatewaySubnet:        plan.GatewaySubnet,
		IGMPSnoopEnable:      plan.IGMPSnoopEnable,
		DhcpGuard:            guard,
		DhcpV6Guard:          plan.DhcpV6Guard,
		LanNetworkIPv6Config: plan.LanNetworkIPv6Config,
		Isolation:            plan.Isolation,
		MldSnoopEnable:       plan.MldSnoopEnable,
		ArpDetectionEnable:   plan.ArpDetectionEnable,
		DhcpL2RelayEnable:    plan.DhcpL2RelayEnable,
		UpnpLanEnable:        plan.UpnpLanEnable,
		QosQueueEnable:       plan.QosQueueEnable,
	}

	// Read-back fields — copy as-is from current; the controller expects
	// them echoed back unchanged.
	if current != nil {
		merged.Application = current.Application
		merged.FastLeaveEnable = current.FastLeaveEnable
		merged.ExistMultiVlan = current.ExistMultiVlan
		merged.TotalIpNum = current.TotalIpNum
		merged.DhcpServerNum = current.DhcpServerNum

		// If the plan omitted gateway binding fields (older code paths
		// may not set them), fall back to the controller's values so
		// /check does not see empty deviceMac / deviceType.
		if merged.DeviceMac == "" {
			merged.DeviceMac = current.DeviceMac
		}
		if merged.DeviceType == 0 {
			merged.DeviceType = current.DeviceType
		}
	}

	// DHCP block: plan wins when provided; otherwise translate current's
	// legacy /api/v2 shape to the openapi/v1 shape and reuse it. Either
	// way, we want IPRangeStart/IPRangeEnd echoed back from current so the
	// /check endpoint sees its own values.
	switch {
	case plan.DHCPSettings != nil:
		merged.DHCPSettings = mergeInterfaceDHCPSettings(current, plan.DHCPSettings)
	case current != nil && current.DHCPSettings != nil:
		merged.DHCPSettings = convertLegacyDHCPToInterface(current.DHCPSettings)
	}

	return merged
}

// mergeInterfaceDHCPSettings overlays the plan's DHCP block (which the
// provider populates from user input — range pool, lease time, DNS source,
// DNS servers) and re-attaches the controller's read-back IP range
// encodings from `current` so the /check endpoint does not flag them as
// missing. The plan owns Enable / Pool / Lease / DNS; current contributes
// IPRangeStart / IPRangeEnd. GatewayMode + Options are taken from current
// when not set by the plan (provider does not model them yet).
func mergeInterfaceDHCPSettings(current *Network, plan *InterfaceDHCPSettings) *InterfaceDHCPSettings {
	merged := *plan // shallow copy — slices share backing array, fine here

	if current == nil || current.DHCPSettings == nil {
		return &merged
	}
	cd := current.DHCPSettings

	// Echo back the controller-computed integer encodings. The /check
	// endpoint sees these fields in its own GET response, so it expects
	// them in our update body too.
	if merged.IPRangeStart == 0 {
		merged.IPRangeStart = cd.IPRangeStart
	}
	if merged.IPRangeEnd == 0 {
		merged.IPRangeEnd = cd.IPRangeEnd
	}
	if merged.GatewayMode == "" {
		if cd.GatewayMode != "" {
			merged.GatewayMode = cd.GatewayMode
		} else {
			// Captured UI bodies always send "auto" for standard LANs;
			// fall back to that when the legacy GET did not surface it.
			merged.GatewayMode = "auto"
		}
	}
	if merged.Options == nil {
		if cd.Options != nil {
			merged.Options = cd.Options
		} else {
			merged.Options = []interface{}{}
		}
	}
	return &merged
}

// convertLegacyDHCPToInterface maps the /api/v2 DHCPSettings shape to the
// openapi/v1 InterfaceDHCPSettings shape. Used by mergeInterfaceLanNetwork
// when the plan does not carry a DHCP block but the current network has
// one (e.g. terraform omitted dhcp_* but the network already has DHCP
// configured — we still need to echo the current state to /check).
func convertLegacyDHCPToInterface(legacy *DHCPSettings) *InterfaceDHCPSettings {
	if legacy == nil {
		return nil
	}

	pool := legacy.IPRangePool
	if len(pool) == 0 && legacy.IPAddrStart != "" && legacy.IPAddrEnd != "" {
		// Legacy may surface only the flat ipaddrStart/ipaddrEnd pair;
		// openapi/v1 expects the pool array.
		pool = []DhcpIPRange{{
			IPAddrStart: legacy.IPAddrStart,
			IPAddrEnd:   legacy.IPAddrEnd,
		}}
	}

	gwMode := legacy.GatewayMode
	if gwMode == "" {
		gwMode = "auto"
	}
	options := legacy.Options
	if options == nil {
		options = []interface{}{}
	}

	return &InterfaceDHCPSettings{
		Enable:       legacy.Enable,
		IPRangePool:  pool,
		Dhcpns:       legacy.Dhcpns,
		PriDns:       legacy.PriDns,
		SecondaryDns: legacy.SecondaryDns,
		LeaseTime:    legacy.LeaseTime,
		GatewayMode:  gwMode,
		Options:      options,
		IPRangeStart: legacy.IPRangeStart,
		IPRangeEnd:   legacy.IPRangeEnd,
	}
}

// UpdateInterfaceNetwork updates an existing L3 (purpose=interface) network
// via the openapi/v1 4-step flow the OC200 v6 UI uses. The wire format was
// captured byte-for-byte from the live OC200 UI and saved at
// dist/probe-openapi-v1-update-uicapture/ for future reference:
//
//  1. POST /openapi/v1/{omadacId}/sites/{siteId}/networks/{id}/param-check
//     — flat lanNetwork body (the merged read-back payload).
//  2. POST /openapi/v1/{omadacId}/sites/{siteId}/networks/{id}/check
//     — wrapped body: {deviceConfig:{}, lanNetwork, skipEnable:true}.
//     Note deviceConfig is empty here; the actual deviceConfig only
//     ships on confirm.
//  3. POST /openapi/v1/{omadacId}/sites/{siteId}/networks/{id}/devices/ports
//     — flat body: {macs:[...], vlanType, vlan, assignIpDeviceType:1}.
//     Replaces the previous (incorrect) /ports-check call.
//  4. PUT  /openapi/v1/{omadacId}/sites/{siteId}/networks/{id}/confirm
//     — METHOD IS PUT, not POST. Body is the {deviceConfig, lanNetwork}
//     envelope — the actual save.
//
// The previous 3-step implementation sent a naked lanNetwork body to /check
// and got "API error -1001: must not be null" because the controller expects
// the wrapped {deviceConfig, lanNetwork, skipEnable} envelope on /check.
//
// The legacy /api/v2/setting/lan/networks/{id} PATCH endpoint categorically
// rejects mutations on interface-purpose networks with "API error -1:
// General error". Use this method for purpose=interface networks; legacy
// UpdateNetwork is fine for purpose=vlan.
//
// Same headers + ?token= omission as CreateInterfaceNetwork.
// Confirm is wrapped in the same bounded -1 retry as Create; param-check,
// check, and devices/ports validate fast and fail fast because empirically
// they do not see transient -1 (no device write happens until confirm).
func (c *Client) UpdateInterfaceNetwork(ctx context.Context, siteID, networkID string, req *InterfaceNetworkCreateRequest) (*Network, error) {
	if err := c.ensureAuth(ctx); err != nil {
		return nil, err
	}

	// Serialize the openapi/v1 mutation path. Same rationale as
	// CreateInterfaceNetwork — the controller's gateway provisioning lane
	// is not safe for concurrent writes; overflow returns errorCode -1.
	c.createMu.Lock()
	defer c.createMu.Unlock()

	// Read-merge: the openapi/v1 /check endpoint demands every field the
	// controller knows about — including computed read-back fields like
	// totalIpNum, dhcpServerNum, application, fastLeaveEnable,
	// existMultiVlan, and the integer ipRangeStart/ipRangeEnd encodings
	// inside dhcpSettings. Hard-coding the UI's defaults proved fragile
	// across controller versions: each upgrade can add a new "must not be
	// null" field. Fetching current state and overlaying the plan keeps
	// us aligned with whatever the controller currently expects.
	current, err := c.GetNetwork(ctx, siteID, networkID)
	if err != nil {
		return nil, fmt.Errorf("loading current network for update: %w", err)
	}
	req.LanNetwork = mergeInterfaceLanNetwork(current, &req.LanNetwork, networkID)
	if err := checkDhcpGuardAllowList(req.LanNetwork.DhcpGuard); err != nil {
		return nil, err
	}

	base := fmt.Sprintf("%s/openapi/v1/%s/sites/%s/networks/%s", c.baseURL, c.omadacID, siteID, networkID)

	// Bounded retry around the FULL 4-step sequence. Previously only the
	// PUT confirm was wrapped, on the assumption that param-check/check/
	// devices-ports validate fast and never see transient -1. In practice,
	// under load (e.g. 10 sequential network updates × 4 openapi/v1 POSTs
	// each), param-check and check have also returned "API error -1:
	// General error". isTransientMinus1 keeps real validation errors
	// (like -1001 "must not be null") failing fast on the first attempt.
	backoffs := []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		err := c.runUpdateSequence(ctx, base, req)
		if err == nil {
			lastErr = nil
			break
		}
		if !isTransientMinus1(err) {
			return nil, err
		}
		lastErr = err
		if attempt == 2 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoffs[attempt]):
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}

	// Confirm responses on update do not reliably echo the full Network
	// object (the create variant returns a networkIdList, update may
	// return an empty result). Re-read via the legacy /api/v2 GET to
	// produce a consistent Network for state.
	return c.GetNetwork(ctx, siteID, networkID)
}

// runUpdateSequence performs the 4-step openapi/v1 update flow:
// param-check, check, devices/ports, and the confirm PUT. Errors from
// each step are wrapped with their step name so callers (and the retry
// loop above) can tell where -1 came from. The actual save only happens
// on step 4 (PUT confirm); steps 1-3 are validation passes.
func (c *Client) runUpdateSequence(ctx context.Context, base string, req *InterfaceNetworkCreateRequest) error {
	// Step 1: param-check. Body is the flat lanNetwork payload (the merged
	// read-back). This is the validation pass that previously lived at
	// /check with the wrong body shape.
	if _, err := c.doOpenAPIRequest(ctx, http.MethodPost, base+"/param-check", req.LanNetwork); err != nil {
		return fmt.Errorf("network update param-check failed: %w", err)
	}

	// Step 2: check. Body wraps lanNetwork in the {deviceConfig:{},
	// lanNetwork, skipEnable:true} envelope per the UI capture. The empty
	// deviceConfig here is intentional — the populated deviceConfig only
	// ships on confirm. map[string]interface{} keeps the empty object
	// explicit (struct{}{} marshals to "{}").
	checkBody := map[string]interface{}{
		"deviceConfig": struct{}{},
		"lanNetwork":   req.LanNetwork,
		"skipEnable":   true,
	}
	if _, err := c.doOpenAPIRequest(ctx, http.MethodPost, base+"/check", checkBody); err != nil {
		return fmt.Errorf("network update check failed: %w", err)
	}

	// Step 3: devices/ports — port-binding validation. Body is the flat
	// {macs, vlanType, vlan, assignIpDeviceType} shape.
	//
	// The UI capture sent macs=[switchMac, gatewayMac]. We currently only
	// have the gateway MAC available cheaply (req.DeviceConfig.DeviceList
	// carries it). Switch MAC discovery would require an extra round trip
	// to enumerate site devices and filter by interface binding — defer
	// that until we observe the controller actually rejecting the
	// single-MAC form. If the controller returns -1001 here we'll iterate.
	macs := make([]string, 0, len(req.DeviceConfig.DeviceList))
	for _, dev := range req.DeviceConfig.DeviceList {
		if dev.Mac != "" {
			macs = append(macs, dev.Mac)
		}
	}
	devicesPortsBody := struct {
		Macs               []string `json:"macs"`
		VlanType           int      `json:"vlanType"`
		Vlan               int      `json:"vlan"`
		AssignIPDeviceType int      `json:"assignIpDeviceType"`
	}{
		Macs:               macs,
		VlanType:           req.LanNetwork.VlanType,
		Vlan:               req.LanNetwork.Vlan,
		AssignIPDeviceType: 1,
	}
	if _, err := c.doOpenAPIRequest(ctx, http.MethodPost, base+"/devices/ports", devicesPortsBody); err != nil {
		return fmt.Errorf("network update devices/ports failed: %w", err)
	}

	// Step 4: confirm — the actual save. METHOD IS PUT (not POST).
	if _, err := c.doOpenAPIRequest(ctx, http.MethodPut, base+"/confirm", req); err != nil {
		return fmt.Errorf("network update confirm failed: %w", err)
	}
	return nil
}

// isTransientMinus1 reports whether err originated from an Omada API
// errorCode == -1 ("General error"). The doOpenAPIRequest path formats
// errors as "API error %d: %s" — we scan for the marker rather than
// plumb a typed error so we do not have to break the existing signature.
// Validation failures use distinct codes (-1001 for "must not be null",
// etc.) and intentionally fail fast without retry.
func isTransientMinus1(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "API error -1:")
}

// doOpenAPIRequest sends a request to the openapi/v1 surface. Adds the
// session-bridge headers the v6 UI uses and omits the ?token= query param.
func (c *Client) doOpenAPIRequest(ctx context.Context, method, url string, body interface{}) (*APIResponse, error) {
	var bodyReader io.Reader
	if body != nil {
		jsonBody, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshaling request body: %w", err)
		}
		bodyReader = bytes.NewReader(jsonBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Csrf-Token", c.token)
	req.Header.Set("Omada-Request-Source", "web-local")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, url, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}

	var apiResp APIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return nil, fmt.Errorf("decoding response (status %d, body: %s): %w", resp.StatusCode, string(respBody), err)
	}
	if apiResp.ErrorCode != 0 {
		return &apiResp, fmt.Errorf("API error %d: %s", apiResp.ErrorCode, apiResp.Msg)
	}
	return &apiResp, nil
}

func (c *Client) CreateNetwork(ctx context.Context, siteID string, network *Network) (*Network, error) {
	// Check for an existing network with the same name (adopt pattern).
	existing, err := c.ListNetworks(ctx, siteID)
	if err != nil {
		return nil, fmt.Errorf("listing networks for adopt check: %w", err)
	}
	for _, n := range existing {
		if n.Name == network.Name {
			// Adopt: return the existing network instead of creating a duplicate.
			return &n, nil
		}
	}

	if network.DhcpGuard != nil {
		if err := checkDhcpGuardAllowList(*network.DhcpGuard); err != nil {
			return nil, err
		}
	}

	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPost, "/setting/lan/networks", network)
	if err != nil {
		return nil, err
	}

	// The API may return a full Network object or just a string ID.
	// Try to unmarshal as a string first (VLAN-only networks return the new ID).
	var networkID string
	if err := json.Unmarshal(resp.Result, &networkID); err == nil && networkID != "" {
		// Got a string ID — do a follow-up GET to retrieve the full object.
		return c.GetNetwork(ctx, siteID, networkID)
	}

	// Otherwise try to unmarshal as a Network object.
	var created Network
	if err := json.Unmarshal(resp.Result, &created); err != nil {
		return nil, fmt.Errorf("decoding created network (raw: %s): %w", string(resp.Result), err)
	}
	if created.ID != "" {
		return &created, nil
	}
	return nil, fmt.Errorf("network created but no ID in response: %s", string(resp.Result))
}

// UpdateNetwork updates an existing LAN network via the legacy
// /api/v2/setting/lan/networks/{id} PATCH endpoint.
//
// IMPORTANT: this endpoint works for purpose=vlan networks only. For
// purpose=interface networks the controller categorically rejects PATCH
// here with "API error -1: General error" — those go through
// UpdateInterfaceNetwork (openapi/v1 4-step param-check / check /
// devices/ports / PUT confirm flow).
//
// Serialization rationale: kept on createMu as a cheap safety net. Legacy
// PATCH is low-volume (vlan-only) and has not been observed to hit the
// throughput-cap issue that motivated serializing CreateInterfaceNetwork,
// but a single extra lock acquisition per vlan update is negligible and
// removes a footgun for any future caller batching many vlan updates.
func (c *Client) UpdateNetwork(ctx context.Context, siteID, networkID string, network *Network) (*Network, error) {
	c.createMu.Lock()
	defer c.createMu.Unlock()

	// Read-modify-write on raw JSON. The controller replaces nested objects
	// on PATCH, so a body built only from typed structs wipes every field the
	// provider does not model (dhcpGuard.mode, dhcpSvr*, future fields).
	rawCurrent, err := c.getNetworkRaw(ctx, siteID, networkID)
	if err != nil {
		return nil, fmt.Errorf("loading current network for update: %w", err)
	}
	payloadJSON, err := json.Marshal(network)
	if err != nil {
		return nil, fmt.Errorf("encoding network payload: %w", err)
	}
	payload, err := decodeRawObject(payloadJSON)
	if err != nil {
		return nil, fmt.Errorf("re-decoding network payload: %w", err)
	}
	deepMergeMaps(rawCurrent, payload)

	// deepMergeMaps keeps keys only present in dst, so an explicit clear
	// (omitted by MarshalJSON) must also be removed from the current object.
	if network != nil && network.DhcpGuard != nil {
		if g, ok := rawCurrent["dhcpGuard"].(map[string]any); ok {
			if network.DhcpGuard.DhcpSvr1 != nil && *network.DhcpGuard.DhcpSvr1 == "" {
				delete(g, "dhcpSvr1")
			}
			if network.DhcpGuard.DhcpSvr2 != nil && *network.DhcpGuard.DhcpSvr2 == "" {
				delete(g, "dhcpSvr2")
			}
		}
	}

	if g, ok := rawCurrent["dhcpGuard"].(map[string]any); ok {
		if en, _ := g["enable"].(bool); en {
			if svr, _ := g["dhcpSvr1"].(string); svr == "" {
				return nil, fmt.Errorf("%s", errDhcpGuardNoServer)
			}
		}
	}

	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPatch, fmt.Sprintf("/setting/lan/networks/%s", networkID), rawCurrent)
	if err != nil {
		return nil, err
	}
	if isEmptyResult(resp.Result) {
		return c.GetNetwork(ctx, siteID, networkID)
	}
	var updated Network
	if err := json.Unmarshal(resp.Result, &updated); err != nil {
		return nil, fmt.Errorf("decoding updated network: %w", err)
	}
	return &updated, nil
}

// DeleteNetwork deletes a LAN network via /api/v2.
//
// Serialized via createMu as a cheap safety net (same rationale as the
// updated UpdateNetwork doc above).
//
// TODO: confirm whether interface-purpose networks need the openapi/v1
// delete endpoint (POST /openapi/v1/.../networks/{id}/delete or similar).
// Capture the UI's delete request before changing — guessing here would
// produce the same -1 errors the Update path hit when we assumed /api/v2.
func (c *Client) DeleteNetwork(ctx context.Context, siteID, networkID string) error {
	c.createMu.Lock()
	defer c.createMu.Unlock()

	_, err := c.doSiteRequest(ctx, siteID, http.MethodDelete, fmt.Sprintf("/setting/lan/networks/%s", networkID), nil)
	return err
}

// ForceProvisionDevice tells the controller to push the latest stored
// configuration to a specific device (gateway / switch / AP). Required
// after creating a purpose=interface network via openapi/v1, because the
// controller stores the new VLAN in its DB but does NOT automatically
// push the device-side config — the ER707 stays "half-provisioned"
// until either someone clicks Force Provision in the OC200 UI or this
// endpoint is called from code.
//
// Endpoint: POST /api/v2/sites/{siteId}/cmd/devices/{deviceMac}/forceProvision
// Body: none.
func (c *Client) ForceProvisionDevice(ctx context.Context, siteID, deviceMac string) error {
	_, err := c.doSiteRequest(ctx, siteID, http.MethodPost, fmt.Sprintf("/cmd/devices/%s/forceProvision", deviceMac), nil)
	return err
}

// --- Wireless Networks (SSIDs) ---

// ListWlanGroups returns all WLAN groups.
func (c *Client) ListWlanGroups(ctx context.Context, siteID string) ([]WlanGroup, error) {
	resp, err := c.doSiteRequestWithParams(ctx, siteID, http.MethodGet, "/setting/wlans", "&currentPage=1&currentPageSize=100", nil)
	if err != nil {
		return nil, err
	}
	var groups []WlanGroup
	if err := decodePaginatedData(resp.Result, &groups); err != nil {
		return nil, fmt.Errorf("decoding wlan groups: %w", err)
	}
	return groups, nil
}

// GetDefaultWlanGroupID returns the first WLAN group's ID (usually "Default").
func (c *Client) GetDefaultWlanGroupID(ctx context.Context, siteID string) (string, error) {
	groups, err := c.ListWlanGroups(ctx, siteID)
	if err != nil {
		return "", err
	}
	if len(groups) == 0 {
		return "", fmt.Errorf("no WLAN groups found")
	}
	return groups[0].ID, nil
}

// GetWlanGroup returns a WLAN group by ID (fetches from list since individual GET is not supported).
func (c *Client) GetWlanGroup(ctx context.Context, siteID, wlanGroupID string) (*WlanGroup, error) {
	groups, err := c.ListWlanGroups(ctx, siteID)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		if g.ID == wlanGroupID {
			return &g, nil
		}
	}
	return nil, fmt.Errorf("WLAN group %q not found", wlanGroupID)
}

// CreateWlanGroup creates a new WLAN group.
func (c *Client) CreateWlanGroup(ctx context.Context, siteID, name string, clone bool) (string, error) {
	req := &WlanGroupCreateRequest{
		Name:  name,
		Clone: clone,
	}
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPost, "/setting/wlans", req)
	if err != nil {
		return "", err
	}
	var result WlanGroupCreateResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		return "", fmt.Errorf("decoding create wlan group result: %w", err)
	}
	return result.WlanID, nil
}

// UpdateWlanGroup renames a WLAN group.
func (c *Client) UpdateWlanGroup(ctx context.Context, siteID, wlanGroupID, name string) error {
	req := &WlanGroupUpdateRequest{Name: name}
	_, err := c.doSiteRequest(ctx, siteID, http.MethodPatch, fmt.Sprintf("/setting/wlans/%s", wlanGroupID), req)
	return err
}

// DeleteWlanGroup deletes a WLAN group.
func (c *Client) DeleteWlanGroup(ctx context.Context, siteID, wlanGroupID string) error {
	_, err := c.doSiteRequest(ctx, siteID, http.MethodDelete, fmt.Sprintf("/setting/wlans/%s", wlanGroupID), nil)
	return err
}

// ListWirelessNetworks returns all SSIDs in a WLAN group.
func (c *Client) ListWirelessNetworks(ctx context.Context, siteID, wlanGroupID string) ([]WirelessNetwork, error) {
	resp, err := c.doSiteRequestWithParams(ctx, siteID, http.MethodGet, fmt.Sprintf("/setting/wlans/%s/ssids", wlanGroupID), "&currentPage=1&currentPageSize=100", nil)
	if err != nil {
		return nil, err
	}
	var ssids []WirelessNetwork
	if err := decodePaginatedData(resp.Result, &ssids); err != nil {
		return nil, fmt.Errorf("decoding SSIDs: %w", err)
	}
	return ssids, nil
}

// GetWirelessNetwork returns a specific SSID.
func (c *Client) GetWirelessNetwork(ctx context.Context, siteID, wlanGroupID, ssidID string) (*WirelessNetwork, error) {
	ssids, err := c.ListWirelessNetworks(ctx, siteID, wlanGroupID)
	if err != nil {
		return nil, err
	}
	for _, s := range ssids {
		if s.ID == ssidID {
			return &s, nil
		}
	}
	return nil, fmt.Errorf("SSID %q not found in WLAN group %q", ssidID, wlanGroupID)
}

// GetWirelessNetworkRaw returns the raw JSON for a specific SSID (needed for PATCH).
func (c *Client) GetWirelessNetworkRaw(ctx context.Context, siteID, wlanGroupID, ssidID string) (map[string]interface{}, error) {
	resp, err := c.doSiteRequestWithParams(ctx, siteID, http.MethodGet, fmt.Sprintf("/setting/wlans/%s/ssids", wlanGroupID), "&currentPage=1&currentPageSize=100", nil)
	if err != nil {
		return nil, err
	}

	var paginated PaginatedResult
	if err := json.Unmarshal(resp.Result, &paginated); err != nil {
		return nil, err
	}

	var ssids []map[string]interface{}
	if err := json.Unmarshal(paginated.Data, &ssids); err != nil {
		return nil, err
	}

	for _, s := range ssids {
		if id, ok := s["id"].(string); ok && id == ssidID {
			return s, nil
		}
	}
	return nil, fmt.Errorf("SSID %q not found", ssidID)
}

// CreateWirelessNetwork creates a new SSID.
func (c *Client) CreateWirelessNetwork(ctx context.Context, siteID, wlanGroupID string, ssid *WirelessNetwork) (*WirelessNetwork, error) {
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPost, fmt.Sprintf("/setting/wlans/%s/ssids", wlanGroupID), ssid)
	if err != nil {
		return nil, err
	}

	// The API returns {"ssidId": "<id>"}, not a full SSID object.
	var createResult struct {
		SsidID string `json:"ssidId"`
	}
	if err := json.Unmarshal(resp.Result, &createResult); err == nil && createResult.SsidID != "" {
		return c.GetWirelessNetwork(ctx, siteID, wlanGroupID, createResult.SsidID)
	}

	// Fallback: try to unmarshal as a full WirelessNetwork.
	var created WirelessNetwork
	if err := json.Unmarshal(resp.Result, &created); err != nil {
		return nil, fmt.Errorf("decoding created SSID (raw: %s): %w", string(resp.Result), err)
	}
	return &created, nil
}

// UpdateWirelessNetwork updates an existing SSID (requires full object).
func (c *Client) UpdateWirelessNetwork(ctx context.Context, siteID, wlanGroupID, ssidID string, ssid map[string]interface{}) (*WirelessNetwork, error) {
	// Remove read-only fields that must not be in PATCH
	readOnlyFields := []string{"id", "idInt", "index", "site", "resource", "vlanEnable", "portalEnable", "accessEnable"}
	for _, f := range readOnlyFields {
		delete(ssid, f)
	}

	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPatch, fmt.Sprintf("/setting/wlans/%s/ssids/%s", wlanGroupID, ssidID), ssid)
	if err != nil {
		return nil, err
	}
	if isEmptyResult(resp.Result) {
		return c.GetWirelessNetwork(ctx, siteID, wlanGroupID, ssidID)
	}
	var updated WirelessNetwork
	if err := json.Unmarshal(resp.Result, &updated); err != nil {
		return nil, fmt.Errorf("decoding updated SSID: %w", err)
	}
	return &updated, nil
}

// DeleteWirelessNetwork deletes an SSID.
func (c *Client) DeleteWirelessNetwork(ctx context.Context, siteID, wlanGroupID, ssidID string) error {
	_, err := c.doSiteRequest(ctx, siteID, http.MethodDelete, fmt.Sprintf("/setting/wlans/%s/ssids/%s", wlanGroupID, ssidID), nil)
	return err
}

// --- Port Profiles ---

// ListPortProfiles returns all LAN port profiles.
func (c *Client) ListPortProfiles(ctx context.Context, siteID string) ([]PortProfile, error) {
	resp, err := c.doSiteRequestWithParams(ctx, siteID, http.MethodGet, "/setting/lan/profiles", "&currentPage=1&currentPageSize=100", nil)
	if err != nil {
		return nil, err
	}
	var profiles []PortProfile
	if err := decodePaginatedData(resp.Result, &profiles); err != nil {
		return nil, fmt.Errorf("decoding port profiles: %w", err)
	}
	return profiles, nil
}

// GetPortProfile returns a port profile by ID.
func (c *Client) GetPortProfile(ctx context.Context, siteID, profileID string) (*PortProfile, error) {
	profiles, err := c.ListPortProfiles(ctx, siteID)
	if err != nil {
		return nil, err
	}
	for _, p := range profiles {
		if p.ID == profileID {
			return &p, nil
		}
	}
	return nil, fmt.Errorf("port profile %q not found", profileID)
}

// CreatePortProfile creates a new port profile, or adopts an existing one with the same name.
func (c *Client) CreatePortProfile(ctx context.Context, siteID string, profile *PortProfile) (*PortProfile, error) {
	// Check if a profile with this name already exists (adopt pattern).
	existing, err := c.ListPortProfiles(ctx, siteID)
	if err == nil {
		for _, p := range existing {
			if p.Name == profile.Name {
				// Adopt the existing profile — update it to match desired state.
				updated, err := c.UpdatePortProfile(ctx, siteID, p.ID, profile)
				if err != nil {
					return nil, fmt.Errorf("adopting existing port profile %q (%s): %w", p.Name, p.ID, err)
				}
				return updated, nil
			}
		}
	}

	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPost, "/setting/lan/profiles", profile)
	if err != nil {
		return nil, err
	}
	var created PortProfile
	if err := json.Unmarshal(resp.Result, &created); err != nil {
		return nil, fmt.Errorf("decoding created port profile: %w", err)
	}
	return &created, nil
}

// UpdatePortProfile updates a port profile via the legacy
// /api/v2/setting/lan/profiles/{id} PATCH endpoint.
//
// Deprecated: on v6 controllers this endpoint returns errorCode -33854
// ("The VLAN configuration for this profile has been disabled in the
// new UI") once the controller marks a profile as managed by the new
// UI. Resource updates now route through UpdatePortProfileV2, which
// hits the openapi/v2 lan-profiles path. Retained for any non-Update
// caller (e.g. CreatePortProfile's adopt path) until each is migrated.
func (c *Client) UpdatePortProfile(ctx context.Context, siteID, profileID string, profile *PortProfile) (*PortProfile, error) {
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPatch, fmt.Sprintf("/setting/lan/profiles/%s", profileID), profile)
	if err != nil {
		return nil, err
	}
	if isEmptyResult(resp.Result) {
		return c.GetPortProfile(ctx, siteID, profileID)
	}
	var updated PortProfile
	if err := json.Unmarshal(resp.Result, &updated); err != nil {
		return nil, fmt.Errorf("decoding updated port profile: %w", err)
	}
	return &updated, nil
}

// UpdatePortProfileV2 updates a port (LAN) profile via the openapi/v2
// endpoint that the v6 controller introduced. The legacy
// /api/v2/setting/lan/profiles/{id} PATCH path returns errorCode -33854
// ("The VLAN configuration for this profile has been disabled in the
// new UI") once the controller marks a profile as managed by the new
// UI (vlanConfigEnable=false); the openapi/v2 path is the only way to
// mutate tagNetworkIds / untagNetworkIds / nativeNetworkId on those
// profiles.
//
// Endpoint: PATCH /openapi/v2/{omadacId}/sites/{siteId}/lan-profiles/{id}
// Body: full PortProfileV2 (read-merge against the existing profile,
// then overlay the three TF-controlled fields). Headers: doOpenAPIRequest
// already adds csrf + omada-request-source.
//
// IMPORTANT: the body MUST include "vlanConfigEnable": true. The error
// message -33854 says VLAN config has been disabled in the new UI;
// setting this flag back to true is the unlock that lets VLAN edits land.
// UpdatePortProfileV2 forces this regardless of what GET reported, so
// callers do not have to remember to flip it.
//
// Serialization: shares createMu with UpdateInterfaceNetwork. Port
// profile and L3 network mutations are different lanes server-side, but
// the gateway-config provisioning queue is the same; concurrent writes
// have been observed to return transient errorCode -1 ("General error")
// on the same throughput-cap that motivated the network serialization.
// One mutex for both keeps the cap predictable.
//
// Retry: bounded retry on errorCode -1 only (same isTransientMinus1
// helper as UpdateInterfaceNetwork). Validation failures (e.g. -33854,
// -1001) intentionally fail fast on the first attempt.
//
// Post-PATCH read-back: the controller response is just
// {"errorCode":0,"msg":"Success."} — no profile echoed back. We re-read
// via the existing GetPortProfile (legacy /api/v2 GET, which still
// returns the full profile shape) to give callers a populated struct
// for state.
//
// NOTE: only Update is captured. CreatePortProfile and DeletePortProfile
// have not been observed returning -33854 and remain on /api/v2. File a
// follow-up if Create starts failing on v6 controllers — the same
// openapi/v2 lan-profiles surface likely exposes a POST.
func (c *Client) UpdatePortProfileV2(ctx context.Context, siteID, profileID string, body *PortProfileV2) (*PortProfile, error) {
	if err := c.ensureAuth(ctx); err != nil {
		return nil, err
	}

	// Serialize against the same gateway-config lane as
	// UpdateInterfaceNetwork. See doc above for rationale.
	c.createMu.Lock()
	defer c.createMu.Unlock()

	// Always force the unlock flag, regardless of caller intent. The
	// whole reason this method exists is that the controller silently
	// flips vlanConfigEnable to false; we MUST flip it back on every
	// PATCH or the controller keeps returning -33854.
	body.VlanConfigEnable = true
	// Defend against nil slices marshalling to "null" — the v6 UI
	// captured these as [] when empty, and the controller is strict.
	if body.UntagNetworkIDs == nil {
		body.UntagNetworkIDs = []string{}
	}
	if body.TagNetworkIDs == nil {
		body.TagNetworkIDs = []string{}
	}
	if body.ESEnableTaggedNetworkIDs == nil {
		body.ESEnableTaggedNetworkIDs = []string{}
	}
	if body.Instances == nil {
		body.Instances = []interface{}{}
	}

	url := fmt.Sprintf("%s/openapi/v2/%s/sites/%s/lan-profiles/%s", c.baseURL, c.omadacID, siteID, profileID)

	// Bounded retry on transient errorCode -1. Mirrors the retry loop
	// in CreateInterfaceNetwork / UpdateInterfaceNetwork.
	backoffs := []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		_, err := c.doOpenAPIRequest(ctx, http.MethodPatch, url, body)
		if err == nil {
			lastErr = nil
			break
		}
		if !isTransientMinus1(err) {
			return nil, err
		}
		lastErr = err
		if attempt == 2 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoffs[attempt]):
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}

	// Response is just {"errorCode":0,"msg":"Success."}. Re-read via
	// the legacy /api/v2 list-and-filter GET to return a populated
	// PortProfile for state.
	return c.GetPortProfile(ctx, siteID, profileID)
}

// DeletePortProfile deletes a port profile.
func (c *Client) DeletePortProfile(ctx context.Context, siteID, profileID string) error {
	_, err := c.doSiteRequest(ctx, siteID, http.MethodDelete, fmt.Sprintf("/setting/lan/profiles/%s", profileID), nil)
	return err
}

// --- Site Settings ---

// SiteSettings represents the full site settings object from GET /setting.
type SiteSettings struct {
	Site                     *SiteSettingsSite         `json:"site,omitempty"`
	AutoUpgrade              *AutoUpgrade              `json:"autoUpgrade,omitempty"`
	Mesh                     *MeshSettings             `json:"mesh,omitempty"`
	SpeedTest                *SpeedTest                `json:"speedTest,omitempty"`
	Alert                    *AlertSettings            `json:"alert,omitempty"`
	RemoteLog                *RemoteLog                `json:"remoteLog,omitempty"`
	AdvancedFeature          *AdvancedFeature          `json:"advancedFeature,omitempty"`
	LLDP                     *LLDPSettings             `json:"lldp,omitempty"`
	BeaconControl            *BeaconControl            `json:"beaconControl,omitempty"`
	BandSteering             *BandSteering             `json:"bandSteering,omitempty"`
	BandSteeringForMultiBand *BandSteeringForMultiBand `json:"bandSteeringForMultiBand,omitempty"`
	AirtimeFairness          *AirtimeFairness          `json:"airtimeFairness,omitempty"`
	LED                      *LEDSettings              `json:"led,omitempty"`
	DeviceAccount            *DeviceAccount            `json:"deviceAccount,omitempty"`
	Roaming                  *RoamingSettings          `json:"roaming,omitempty"`
	RememberDevice           *RememberDevice           `json:"rememberDevice,omitempty"`
}

// SiteSettingsSite holds the core site identity fields within settings.
type SiteSettingsSite struct {
	Key      string `json:"key,omitempty"`
	Name     string `json:"name,omitempty"`
	Region   string `json:"region,omitempty"`
	TimeZone string `json:"timeZone,omitempty"`
	Scenario string `json:"scenario,omitempty"`
}

// AutoUpgrade controls automatic firmware upgrade.
type AutoUpgrade struct {
	Enable bool `json:"enable"`
}

// MeshSettings controls mesh networking.
type MeshSettings struct {
	MeshEnable         bool `json:"meshEnable"`
	AutoFailoverEnable bool `json:"autoFailoverEnable"`
	DefGatewayEnable   bool `json:"defGatewayEnable"`
	FullSector         bool `json:"fullSector"`
}

// SpeedTest controls the speed test schedule.
type SpeedTest struct {
	Enable   bool `json:"enable"`
	Interval int  `json:"interval,omitempty"`
}

// AlertSettings controls alert notifications.
type AlertSettings struct {
	Enable      bool `json:"enable"`
	DelayEnable bool `json:"delayEnable"`
	Delay       int  `json:"delay,omitempty"`
}

// RemoteLog controls syslog remote logging.
type RemoteLog struct {
	Enable        bool   `json:"enable"`
	Server        string `json:"server,omitempty"`
	Port          int    `json:"port,omitempty"`
	MoreClientLog bool   `json:"moreClientLog"`
}

// AdvancedFeature controls the advanced features toggle.
type AdvancedFeature struct {
	Enable bool `json:"enable"`
}

// LLDPSettings controls the LLDP protocol toggle.
type LLDPSettings struct {
	Enable bool `json:"enable"`
}

// BeaconControl holds Wi-Fi beacon and DTIM settings per band.
type BeaconControl struct {
	BeaconIntvMode2g         int `json:"beaconIntvMode2g"`
	DtimPeriod2g             int `json:"dtimPeriod2g"`
	RtsThreshold2g           int `json:"rtsThreshold2g"`
	FragmentationThreshold2g int `json:"fragmentationThreshold2g"`
	BeaconIntvMode5g         int `json:"beaconIntvMode5g"`
	DtimPeriod5g             int `json:"dtimPeriod5g"`
	RtsThreshold5g           int `json:"rtsThreshold5g"`
	FragmentationThreshold5g int `json:"fragmentationThreshold5g"`
	BeaconInterval6g         int `json:"beaconInterval6g"`
	BeaconIntvMode6g         int `json:"beaconIntvMode6g"`
	DtimPeriod6g             int `json:"dtimPeriod6g"`
	RtsThreshold6g           int `json:"rtsThreshold6g"`
	FragmentationThreshold6g int `json:"fragmentationThreshold6g"`
}

// BandSteering controls band steering parameters.
type BandSteering struct {
	Enable              bool `json:"enable"`
	ConnectionThreshold int  `json:"connectionThreshold,omitempty"`
	DifferenceThreshold int  `json:"differenceThreshold,omitempty"`
	MaxFailures         int  `json:"maxFailures,omitempty"`
}

// BandSteeringForMultiBand controls multi-band steering mode.
type BandSteeringForMultiBand struct {
	Mode int `json:"mode"`
}

// AirtimeFairness controls airtime fairness per band.
type AirtimeFairness struct {
	Enable2g bool `json:"enable2g"`
	Enable5g bool `json:"enable5g"`
	Enable6g bool `json:"enable6g"`
}

// LEDSettings controls AP LED on/off.
type LEDSettings struct {
	Enable bool `json:"enable"`
}

// DeviceAccount holds device SSH/management credentials.
type DeviceAccount struct {
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// RoamingSettings controls fast and AI roaming.
type RoamingSettings struct {
	FastRoamingEnable         bool `json:"fastRoamingEnable"`
	AiRoamingEnable           bool `json:"aiRoamingEnable"`
	DualBand11kReportEnable   bool `json:"dualBand11kReportEnable"`
	ForceDisassociationEnable bool `json:"forceDisassociationEnable"`
	NonStickRoamingEnable     bool `json:"nonStickRoamingEnable"`
	NonPingPongRoamingEnable  bool `json:"nonPingPongRoamingEnable"`
}

// RememberDevice controls the remember device toggle.
type RememberDevice struct {
	Enable bool `json:"enable"`
}

// GetSiteSettings returns the full site settings for the given site.
func (c *Client) GetSiteSettings(ctx context.Context, siteID string) (*SiteSettings, error) {
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodGet, "/setting", nil)
	if err != nil {
		return nil, err
	}
	var settings SiteSettings
	if err := json.Unmarshal(resp.Result, &settings); err != nil {
		return nil, fmt.Errorf("decoding site settings: %w", err)
	}
	return &settings, nil
}

// UpdateSiteSettings patches site settings with the provided partial object.
// The Omada API may return an empty result body on success (e.g., when
// deviceAccount is omitted). In that case, we do a follow-up GET.
func (c *Client) UpdateSiteSettings(ctx context.Context, siteID string, settings *SiteSettings) (*SiteSettings, error) {
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPatch, "/setting", settings)
	if err != nil {
		return nil, err
	}
	if isEmptyResult(resp.Result) {
		return c.GetSiteSettings(ctx, siteID)
	}
	var updated SiteSettings
	if err := json.Unmarshal(resp.Result, &updated); err != nil {
		return nil, fmt.Errorf("decoding updated site settings: %w", err)
	}
	return &updated, nil
}

// --- Devices ---

// Device represents a device in the Omada controller (AP, switch, gateway).
type Device struct {
	Type            string  `json:"type"`
	MAC             string  `json:"mac"`
	Name            string  `json:"name"`
	Model           string  `json:"model"`
	ModelVersion    string  `json:"modelVersion,omitempty"`
	FirmwareVersion string  `json:"firmwareVersion,omitempty"`
	Version         string  `json:"version,omitempty"`
	IP              string  `json:"ip"`
	Status          int     `json:"status"`
	StatusCategory  int     `json:"statusCategory,omitempty"`
	Uptime          string  `json:"uptime,omitempty"`
	UptimeLong      int64   `json:"uptimeLong,omitempty"`
	CPUUtil         float64 `json:"cpuUtil,omitempty"`
	MemUtil         float64 `json:"memUtil,omitempty"`
	ClientNum       int     `json:"clientNum,omitempty"`
}

// APRadioSetting represents radio configuration for 2.4GHz or 5GHz.
type APRadioSetting struct {
	RadioEnable  bool   `json:"radioEnable"`
	ChannelWidth string `json:"channelWidth"`
	Channel      string `json:"channel"`
	TxPower      int    `json:"txPower"`
	TxPowerLevel int    `json:"txPowerLevel"`
	Freq         int    `json:"freq,omitempty"`
	WirelessMode int    `json:"wirelessMode,omitempty"`
}

// APIPSetting holds IP configuration for the AP.
type APIPSetting struct {
	Mode         string `json:"mode"`
	Fallback     bool   `json:"fallback"`
	FallbackIP   string `json:"fallbackIp,omitempty"`
	FallbackMask string `json:"fallbackMask,omitempty"`
	FallbackGate string `json:"fallbackGate,omitempty"`
	UseFixedAddr bool   `json:"useFixedAddr"`
}

// APMVlanSetting holds management VLAN settings.
type APMVlanSetting struct {
	Mode         int    `json:"mode"`
	LanNetworkID string `json:"lanNetworkId,omitempty"`
}

// APLBSetting holds load balancing settings per band.
type APLBSetting struct {
	LBEnable   bool `json:"lbEnable"`
	MaxClients int  `json:"maxClients,omitempty"`
}

// APRSSISetting holds RSSI threshold settings per band.
type APRSSISetting struct {
	RSSIEnable bool `json:"rssiEnable"`
	Threshold  int  `json:"threshold,omitempty"`
}

// APQoSSetting holds QoS/WMM settings per band.
type APQoSSetting struct {
	WmmEnable         bool `json:"wmmEnable"`
	NoAcknowledgement bool `json:"noAcknowledgement"`
	DeliveryEnable    bool `json:"deliveryEnable"`
}

// APL3AccessSetting holds L3 management access settings.
type APL3AccessSetting struct {
	Enable bool `json:"enable"`
}

// APSSIDOverride represents a per-SSID override on an AP.
type APSSIDOverride struct {
	Index        int    `json:"index"`
	GlobalSsid   string `json:"globalSsid,omitempty"`
	SupportBands []int  `json:"supportBands,omitempty"`
	SSIDEnable   bool   `json:"ssidEnable"`
	Enable       bool   `json:"enable"`
	SSID         string `json:"ssid,omitempty"`
	PSK          string `json:"psk,omitempty"`
	VlanEnable   bool   `json:"vlanEnable,omitempty"`
	VlanID       int    `json:"vlanId,omitempty"`
	Security     int    `json:"security,omitempty"`
}

// APLanPortSetting represents per-LAN-port config on an AP.
type APLanPortSetting struct {
	LanPort            interface{} `json:"lanPort"`
	PortType           int         `json:"portType,omitempty"`
	SupportVlan        bool        `json:"supportVlan,omitempty"`
	LocalVlanEnable    bool        `json:"localVlanEnable,omitempty"`
	SupportPoe         bool        `json:"supportPoe,omitempty"`
	PoeOutEnable       bool        `json:"poeOutEnable,omitempty"`
	Dot1xEnable        bool        `json:"dot1xEnable,omitempty"`
	MabEnable          bool        `json:"mabEnable,omitempty"`
	TaggedNetworkIDs   []string    `json:"taggedNetworkId,omitempty"`
	UntaggedNetworkIDs []string    `json:"untaggedNetworkId,omitempty"`
	Status             int         `json:"status,omitempty"`
	Name               string      `json:"name,omitempty"`
}

// APConfig represents the full configurable AP object from GET /eaps/{mac}.
// Fields that may be absent on certain AP models use pointer types so we can
// distinguish absent from zero value.
type APConfig struct {
	Type            string          `json:"type,omitempty"`
	MAC             string          `json:"mac,omitempty"`
	Name            string          `json:"name"`
	Model           string          `json:"model,omitempty"`
	IP              string          `json:"ip,omitempty"`
	Status          int             `json:"status,omitempty"`
	FirmwareVersion string          `json:"firmwareVersion,omitempty"`
	WlanID          string          `json:"wlanId,omitempty"`
	RadioSetting2g  *APRadioSetting `json:"radioSetting2g,omitempty"`
	RadioSetting5g  *APRadioSetting `json:"radioSetting5g,omitempty"`
	IPSetting       *APIPSetting    `json:"ipSetting,omitempty"`
	LEDSetting      int             `json:"ledSetting"`

	// Pointer fields — absent on some AP models (nil = unsupported by hardware)
	LLDPEnable           *int  `json:"lldpEnable,omitempty"`
	OFDMAEnable2g        *bool `json:"ofdmaEnable2g,omitempty"`
	OFDMAEnable5g        *bool `json:"ofdmaEnable5g,omitempty"`
	LoopbackDetectEnable *bool `json:"loopbackDetectEnable,omitempty"`

	MVlanEnable     bool               `json:"mvlanEnable"`
	MVlanSetting    *APMVlanSetting    `json:"mvlanSetting,omitempty"`
	L3AccessSetting *APL3AccessSetting `json:"l3AccessSetting,omitempty"`
	LBSetting2g     *APLBSetting       `json:"lbSetting2g,omitempty"`
	LBSetting5g     *APLBSetting       `json:"lbSetting5g,omitempty"`
	RSSISetting2g   *APRSSISetting     `json:"rssiSetting2g,omitempty"`
	RSSISetting5g   *APRSSISetting     `json:"rssiSetting5g,omitempty"`
	QoSSetting2g    *APQoSSetting      `json:"qosSetting2g,omitempty"`
	QoSSetting5g    *APQoSSetting      `json:"qosSetting5g,omitempty"`
	AnyPoeEnable    bool               `json:"anyPoeEnable,omitempty"`
	IPv6Enable      bool               `json:"ipv6Enable,omitempty"`

	// Complex nested fields stored as raw JSON — parsed separately when needed
	SSIDOverrides   json.RawMessage `json:"ssidOverrides,omitempty"`
	LanPortSettings json.RawMessage `json:"lanPortSettings,omitempty"`
}

// ListDevices returns all devices in the given site.
// The devices endpoint returns a plain JSON array (not paginated).
func (c *Client) ListDevices(ctx context.Context, siteID string) ([]Device, error) {
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodGet, "/devices", nil)
	if err != nil {
		return nil, err
	}
	var devices []Device
	if err := json.Unmarshal(resp.Result, &devices); err != nil {
		return nil, fmt.Errorf("decoding devices: %w", err)
	}
	return devices, nil
}

// GetAPConfig returns the full configuration for an AP by MAC address.
func (c *Client) GetAPConfig(ctx context.Context, siteID, mac string) (*APConfig, error) {
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodGet, fmt.Sprintf("/eaps/%s", mac), nil)
	if err != nil {
		return nil, err
	}
	var config APConfig
	if err := json.Unmarshal(resp.Result, &config); err != nil {
		return nil, fmt.Errorf("decoding AP config: %w", err)
	}
	return &config, nil
}

// GetAPConfigRaw returns the raw JSON for an AP (needed for PATCH).
func (c *Client) GetAPConfigRaw(ctx context.Context, siteID, mac string) (map[string]interface{}, error) {
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodGet, fmt.Sprintf("/eaps/%s", mac), nil)
	if err != nil {
		return nil, err
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(resp.Result, &raw); err != nil {
		return nil, fmt.Errorf("decoding AP config raw: %w", err)
	}
	return raw, nil
}

// UpdateAPConfig updates AP general configuration via PATCH /eaps/{mac}.
// This handles: name, wlanId, ledSetting, ipSetting, mvlanEnable, mvlanSetting,
// loopbackDetectEnable. Radio, advanced (OFDMA/LB/RSSI), and services (LLDP/L3)
// settings must be updated via their dedicated endpoints.
func (c *Client) UpdateAPConfig(ctx context.Context, siteID, mac string, config map[string]interface{}) (*APConfig, error) {
	// Remove read-only / status fields that must not be in PATCH
	readOnlyFields := []string{
		"type", "mac", "model", "modelVersion", "ip", "status", "statusCategory",
		"firmwareVersion", "version", "uptime", "uptimeLong", "cpuUtil", "memUtil",
		"clientNum", "deviceMisc", "devCap", "wp2g", "wp5g",
		"radioTraffic2g", "radioTraffic5g", "wiredUplink", "lanTraffic",
		"lastSeen", "needUpgrade", "fwDownloadStatus", "adoptFailType",
		"site", "compatible", "showModel", "snmpLocation",
	}
	for _, f := range readOnlyFields {
		delete(config, f)
	}

	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPatch, fmt.Sprintf("/eaps/%s", mac), config)
	if err != nil {
		return nil, err
	}
	if isEmptyResult(resp.Result) {
		return c.GetAPConfig(ctx, siteID, mac)
	}
	var updated APConfig
	if err := json.Unmarshal(resp.Result, &updated); err != nil {
		return nil, fmt.Errorf("decoding updated AP config: %w", err)
	}
	return &updated, nil
}

// APRadioConfig is the payload for PUT /eaps/{mac}/config/radios.
// The Omada API ignores radio settings sent via the main PATCH endpoint;
// they must be sent to this dedicated endpoint.
type APRadioConfig struct {
	RadioSetting2g *APRadioSetting `json:"radioSetting2g,omitempty"`
	RadioSetting5g *APRadioSetting `json:"radioSetting5g,omitempty"`
}

// APAdvancedConfig is the payload for PUT /eaps/{mac}/config/advanced.
// Handles OFDMA, load balancing, RSSI, and QoS settings.
// The Omada API ignores these fields when sent via the main PATCH endpoint.
type APAdvancedConfig struct {
	OFDMAEnable2g *bool          `json:"ofdmaEnable2g,omitempty"`
	OFDMAEnable5g *bool          `json:"ofdmaEnable5g,omitempty"`
	LBSetting2g   *APLBSetting   `json:"lbSetting2g,omitempty"`
	LBSetting5g   *APLBSetting   `json:"lbSetting5g,omitempty"`
	RSSISetting2g *APRSSISetting `json:"rssiSetting2g,omitempty"`
	RSSISetting5g *APRSSISetting `json:"rssiSetting5g,omitempty"`
	QoSSetting2g  *APQoSSetting  `json:"qosSetting2g,omitempty"`
	QoSSetting5g  *APQoSSetting  `json:"qosSetting5g,omitempty"`
}

// APServicesConfig is the payload for PUT /eaps/{mac}/config/services.
// Handles LLDP and L3 access settings.
// The Omada API ignores these fields when sent via the main PATCH endpoint.
type APServicesConfig struct {
	LLDPEnable      *int               `json:"lldpEnable,omitempty"`
	L3AccessSetting *APL3AccessSetting `json:"l3AccessSetting,omitempty"`
	SNMP            *SwitchSNMP        `json:"snmp,omitempty"`
}

// UpdateAPRadioConfig updates AP radio settings via PUT /eaps/{mac}/config/radios.
func (c *Client) UpdateAPRadioConfig(ctx context.Context, siteID, mac string, config *APRadioConfig) error {
	_, err := c.doSiteRequest(ctx, siteID, http.MethodPut, fmt.Sprintf("/eaps/%s/config/radios", mac), config)
	return err
}

// UpdateAPAdvancedConfig updates AP advanced settings via PUT /eaps/{mac}/config/advanced.
func (c *Client) UpdateAPAdvancedConfig(ctx context.Context, siteID, mac string, config *APAdvancedConfig) error {
	_, err := c.doSiteRequest(ctx, siteID, http.MethodPut, fmt.Sprintf("/eaps/%s/config/advanced", mac), config)
	return err
}

// UpdateAPServicesConfig updates AP services settings via PUT /eaps/{mac}/config/services.
func (c *Client) UpdateAPServicesConfig(ctx context.Context, siteID, mac string, config *APServicesConfig) error {
	_, err := c.doSiteRequest(ctx, siteID, http.MethodPut, fmt.Sprintf("/eaps/%s/config/services", mac), config)
	return err
}

// --- Switch Devices ---
//
// The Omada controller uses different API path prefixes for Agile Series (ES)
// switches vs standard switches:
//
//   Standard:      /switches/{mac}/...
//   Agile Series:  /switches/es/{mac}/...
//
// Detection is automatic:
//   - GET always tries /switches/{mac} first. If the controller returns error
//     -39742 ("Agile Series Switch should use the corresponding path"), the
//     request is automatically retried with /switches/es/{mac}.
//   - Write operations use the "es" boolean field present in the GET response
//     to select the correct path.
//
// Port updates (PATCH /switches/{mac}/ports/{port}) work universally across
// all switch series and do not require the /es/ prefix.

// SwitchIPSetting holds IP configuration for a switch.
type SwitchIPSetting struct {
	Mode         string `json:"mode"`
	Fallback     bool   `json:"fallback"`
	FallbackIP   string `json:"fallbackIp,omitempty"`
	FallbackMask string `json:"fallbackMask,omitempty"`
	FallbackGate string `json:"fallbackGate,omitempty"`
}

// SwitchSNMP holds SNMP settings for a switch.
type SwitchSNMP struct {
	Location string `json:"location"`
	Contact  string `json:"contact"`
}

// MirroredPortRef is a single entry in the per-switch GET mirroredPorts array.
// The per-switch read returns objects {port, portName} — not flat ints.
// The write body (SwitchPortV2.MirroredPorts []int) uses flat ints; these are
// two distinct wire shapes.
type MirroredPortRef struct {
	Port int `json:"port"`
}

// SwitchPort represents a port configuration on a switch.
type SwitchPort struct {
	ID                        string            `json:"id,omitempty"`
	Port                      int               `json:"port"`
	Name                      string            `json:"name"`
	Disable                   bool              `json:"disable"`
	Type                      int               `json:"type"`
	MaxSpeed                  int               `json:"maxSpeed,omitempty"`
	NativeNetworkID           string            `json:"nativeNetworkId,omitempty"`
	NetworkTagsSetting        int               `json:"networkTagsSetting"`
	TagNetworkIDs             []string          `json:"tagNetworkIds"`
	UntagNetworkIDs           []string          `json:"untagNetworkIds"`
	VoiceNetworkEnable        bool              `json:"voiceNetworkEnable"`
	VoiceDscpEnable           bool              `json:"voiceDscpEnable"`
	ProfileID                 string            `json:"profileId"`
	ProfileName               string            `json:"profileName,omitempty"`
	ProfileOverrideEnable     bool              `json:"profileOverrideEnable"`
	ProfileVlanOverrideEnable bool              `json:"profileVlanOverrideEnable"`
	Operation                 string            `json:"operation,omitempty"`
	MirroredPorts             []MirroredPortRef `json:"mirroredPorts,omitempty"`
	// Speed is the LIVE negotiated link speed (api/v2 mirrors portStatus.linkSpeed).
	// It is an observation, never the configured value.
	Speed int `json:"speed"`
	// LinkSpeed and Duplex are the CONFIGURED values, only present on the
	// per-port detail endpoint. nil when the detail read was not available.
	LinkSpeed *int `json:"linkSpeed,omitempty"`
	Duplex    *int `json:"duplex,omitempty"`
}

// SwitchPortV2 is the openapi/v1 PATCH body for a single switch port.
// Distinct from SwitchPort (the api/v2 GET shape). The field set was captured
// from the v6 web UI; api/v2-only fields (port, disable, voiceDscpEnable,
// type, maxSpeed) are intentionally absent. tagIds replaces tagNetworkIds;
// untagNetworkIds is dropped (controller derives untag=[native] automatically).
//
// Pointer fields follow the Unknown/Null/Known rule:
//   - nil   → omitted from JSON (Unknown — controller preserves current value)
//   - &zero → sent as zero (Known or Null — explicit intent)
//   - &v    → sent as v
//
// This prevents clobbering fields the user did not configure.
type SwitchPortV2 struct {
	Name                      string    `json:"name"`
	ProfileID                 string    `json:"profileId,omitempty"`
	ProfileOverrideEnable     bool      `json:"profileOverrideEnable"`
	ProfileVlanOverrideEnable bool      `json:"profileVlanOverrideEnable"`
	NativeNetworkID           string    `json:"nativeNetworkId,omitempty"`
	NetworkTagsSetting        *int      `json:"networkTagsSetting,omitempty"`
	TagIDs                    *[]string `json:"tagIds,omitempty"`
	VoiceNetworkEnable        bool      `json:"voiceNetworkEnable"`
	LinkSpeed                 *int      `json:"linkSpeed,omitempty"`
	Duplex                    *int      `json:"duplex,omitempty"`
	Operation                 string    `json:"operation,omitempty"`
	MirroredPorts             []int     `json:"mirroredPorts,omitempty"`
}

// SwitchServiceConfig is the payload for PUT /switches/{mac}/config/service.
// Handles loopback detection and STP settings.
// The Omada API ignores these fields when sent via the general config endpoint.
type SwitchServiceConfig struct {
	LoopbackDetectEnable bool `json:"loopbackDetectEnable"`
	STP                  *int `json:"stp,omitempty"`
}

// SwitchConfig represents the full configurable switch object from GET /switches/{mac}.
type SwitchConfig struct {
	Type                 string           `json:"type,omitempty"`
	MAC                  string           `json:"mac,omitempty"`
	Name                 string           `json:"name"`
	Model                string           `json:"model,omitempty"`
	IP                   string           `json:"ip,omitempty"`
	Status               int              `json:"status,omitempty"`
	FirmwareVersion      string           `json:"firmwareVersion,omitempty"`
	LEDSetting           int              `json:"ledSetting"`
	MVlanNetworkID       string           `json:"mvlanNetworkId,omitempty"`
	IPSetting            *SwitchIPSetting `json:"ipSetting,omitempty"`
	LoopbackDetectEnable bool             `json:"loopbackDetectEnable"`
	STP                  int              `json:"stp"`
	Priority             int              `json:"priority"`
	HelloTime            int              `json:"helloTime"`
	MaxAge               int              `json:"maxAge"`
	ForwardDelay         int              `json:"forwardDelay"`
	TxHoldCount          int              `json:"txHoldCount"`
	MaxHops              int              `json:"maxHops"`
	SNMP                 *SwitchSNMP      `json:"snmp,omitempty"`
	Jumbo                int              `json:"jumbo"`
	LagHashAlg           int              `json:"lagHashAlg"`
	Ports                []SwitchPort     `json:"ports,omitempty"`
	// Complex fields stored as raw JSON
	Lags json.RawMessage `json:"lags,omitempty"`
}

// getSwitchRaw fetches raw switch config, automatically retrying with the
// Agile Series path (/switches/es/{mac}) if the standard path returns -39742.
func (c *Client) getSwitchRaw(ctx context.Context, siteID, mac string) (map[string]interface{}, error) {
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodGet, fmt.Sprintf("/switches/%s", mac), nil)
	if err != nil {
		if isAgileSeriesError(err) {
			resp, err = c.doSiteRequest(ctx, siteID, http.MethodGet, fmt.Sprintf("/switches/es/%s", mac), nil)
			if err != nil {
				return nil, err
			}
		} else {
			return nil, err
		}
	}
	var raw map[string]interface{}
	if err := json.Unmarshal(resp.Result, &raw); err != nil {
		return nil, fmt.Errorf("decoding switch config raw: %w", err)
	}
	return raw, nil
}

// GetSwitchConfig returns the full configuration for a switch by MAC address.
// Automatically handles both standard and Agile Series (ES) switches.
func (c *Client) GetSwitchConfig(ctx context.Context, siteID, mac string) (*SwitchConfig, error) {
	raw, err := c.getSwitchRaw(ctx, siteID, mac)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("re-marshaling switch config: %w", err)
	}
	var config SwitchConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("decoding switch config: %w", err)
	}
	return &config, nil
}

// GetSwitchConfigRaw returns the raw JSON for a switch.
// Automatically handles both standard and Agile Series (ES) switches.
func (c *Client) GetSwitchConfigRaw(ctx context.Context, siteID, mac string) (map[string]interface{}, error) {
	return c.getSwitchRaw(ctx, siteID, mac)
}

// UpdateSwitchConfig updates switch-level general configuration.
//
// The path prefix is selected based on the "es" field in the raw GET response:
//   - Agile Series (ES): PATCH /switches/es/{mac}/config/general
//   - Standard switches: PATCH /switches/{mac}/config/general
//
// The /config/general path was confirmed via browser capture on an ES205G
// (Agile Series). The standard switch path follows the same convention by
// analogy — community testing on TL/JetStream series is welcome.
//
// Port updates are handled separately by UpdateSwitchPort.
func (c *Client) UpdateSwitchConfig(ctx context.Context, siteID, mac string, config map[string]interface{}) (*SwitchConfig, error) {
	readOnlyFields := []string{
		"type", "mac", "model", "modelVersion", "compoundModel", "showModel",
		"firmwareVersion", "version", "hwVersion", "ip", "publicIp",
		"status", "statusCategory", "site", "siteName", "omadacId",
		"compatible", "category", "sn", "addedInAdvanced", "customId",
		"remember", "rememberDevice", "boundSiteTemplate", "deviceSeriesType",
		"resource", "ecspFirstVersion", "deviceMisc", "devCap",
		"lastSeen", "needUpgrade", "uptime", "uptimeLong", "cpuUtil", "memUtil",
		"poeTotalPower", "poeRemain", "poeRemainPercent", "fanStatus",
		"download", "upload", "supportVlanIf", "speeds", "loop", "loopbackNum",
		"sdm", "terminalPrefix", "supportHealth", "downlinkList",
		"tagIds", "ipv6List", "ports", "lags",
	}
	for _, f := range readOnlyFields {
		delete(config, f)
	}

	// Determine series from the "es" field then remove it before sending
	// Note, the v1 API shows a PATCH for this, but v2 seems to require a PUT
	// THIS WAS ONLY TESTED USING ES SWITCH
	// ITS POSSIBLE ITS PUT FOR ES AND PATCH FOR THE REST (but that would be odd)
	isES, _ := config["es"].(bool)
	delete(config, "es")

	var path string
	if isES {
		path = fmt.Sprintf("/switches/es/%s/config/general", mac)
	} else {
		path = fmt.Sprintf("/switches/%s/config/general", mac)
	}

	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPut, path, config)
	if err != nil {
		return nil, err
	}
	if isEmptyResult(resp.Result) {
		return c.GetSwitchConfig(ctx, siteID, mac)
	}
	var updated SwitchConfig
	if err := json.Unmarshal(resp.Result, &updated); err != nil {
		return nil, fmt.Errorf("decoding updated switch config: %w", err)
	}
	return &updated, nil
}

// UpdateSwitchPort updates a single port on a switch via PATCH /switches/{mac}/ports/{port}.
// This endpoint works universally across all switch series without the /es/ prefix.
func (c *Client) UpdateSwitchPort(ctx context.Context, siteID, mac string, port int, config map[string]interface{}) error {
	_, err := c.doSiteRequest(ctx, siteID, http.MethodPatch, fmt.Sprintf("/switches/%s/ports/%d", mac, port), config)
	return err
}

// UpdateSwitchPortV2 PATCHes a single switch port via the openapi/v1 surface,
// mirroring UpdatePortProfileV2. Auth is via Csrf-Token header (no ?token=).
//
// The method:
//  1. Forces ProfileOverrideEnable=true when Operation=="mirroring" — the
//     controller requires Custom mode (override) for mirroring to persist.
//  2. Forces ProfileVlanOverrideEnable=true when ProfileOverrideEnable is true
//     and NativeNetworkID is non-empty (access_* profiles require it; omitting
//     it returns -39840).
//  3. VLAN derivation for profiles with vlanConfigEnable=false: when override
//     is off and no explicit NativeNetworkID is set, fetches the bound profile
//     and copies its nativeNetworkId, networkTagsSetting, and tagNetworkIds
//     into the body, setting profileVlanOverrideEnable=true. This prevents
//     -39840 for access_*/trunk_* profiles whose VLAN the openapi surface
//     cannot derive server-side. Best-effort: on profile fetch error the PATCH
//     is sent as-is and the controller returns its own descriptive error.
//  4. Nil pointer fields (Unknown Terraform attrs) are omitted from JSON so
//     the controller preserves current values — no nil-to-empty coercion.
//  5. Retries on transient errorCode -1 with 500ms/1s/2s backoffs.
//  6. Re-reads the port via the legacy api/v2 GET and returns the full
//     SwitchPort struct (the openapi PATCH response is just {errorCode:0}).
//
// Read path stays api/v2 (ADR-5). The legacy UpdateSwitchPort remains intact.
func (c *Client) UpdateSwitchPortV2(ctx context.Context, siteID, mac string, port int, body *SwitchPortV2) (*SwitchPort, error) {
	if err := c.ensureAuth(ctx); err != nil {
		return nil, err
	}

	// Serialize on the same gateway/provisioning lane as UpdatePortProfileV2.
	c.createMu.Lock()
	defer c.createMu.Unlock()

	// Mirroring requires Custom (override) mode — force it so the operation
	// persists after apply instead of reverting to Switching.
	if body.Operation == "mirroring" {
		body.ProfileOverrideEnable = true
	}

	// Force profileVlanOverrideEnable for access_* profiles. The controller
	// silently requires it when profileOverrideEnable=true + nativeNetworkId
	// is set; omitting it returns -39840.
	if body.ProfileOverrideEnable && body.NativeNetworkID != "" {
		body.ProfileVlanOverrideEnable = true
	}

	// VLAN derivation for profiles with vlanConfigEnable=false.
	// The openapi/v1 write path does NOT derive VLAN server-side (unlike
	// the legacy api/v2 write). When a profile has vlanConfigEnable=false
	// and the caller has not supplied an override or explicit native VLAN,
	// we fetch the profile and copy its VLAN settings into the body so the
	// controller accepts the request (otherwise it returns -39840).
	// This is best-effort: if the profile fetch fails we proceed without
	// derivation and let the controller return its own descriptive error.
	if !body.ProfileOverrideEnable && body.ProfileID != "" && body.NativeNetworkID == "" {
		if prof, err := c.GetPortProfile(ctx, siteID, body.ProfileID); err == nil && !prof.VlanConfigEnable {
			body.ProfileVlanOverrideEnable = true
			body.NativeNetworkID = prof.NativeNetworkID
			nts := prof.NetworkTagsSetting
			body.NetworkTagsSetting = &nts
			if prof.TagNetworkIDs == nil {
				empty := []string{}
				body.TagIDs = &empty
			} else {
				body.TagIDs = &prof.TagNetworkIDs
			}
		}
	}

	// NOTE: nil TagIDs pointer is intentional — it means "omit from JSON so
	// the controller preserves current tagged VLANs". Do NOT coerce nil to [].
	// The caller (buildSwitchPortV2Body) sets &[]string{} when the model is
	// Null (user explicitly cleared), which marshals as [].

	url := fmt.Sprintf("%s/openapi/v1/%s/sites/%s/switches/%s/ports/%d",
		c.baseURL, c.omadacID, siteID, mac, port)

	// Bounded retry on transient errorCode -1. Mirrors UpdatePortProfileV2.
	backoffs := []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		_, err := c.doOpenAPIRequest(ctx, http.MethodPatch, url, body)
		if err == nil {
			lastErr = nil
			break
		}
		if !isTransientMinus1(err) {
			return nil, err
		}
		lastErr = err
		if attempt == 2 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoffs[attempt]):
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}

	// Response is just {"errorCode":0,"msg":"Success."}. Re-read via the
	// legacy api/v2 GET to return a populated SwitchPort for state.
	return c.GetSwitchPort(ctx, siteID, mac, port)
}

// GetSwitchPort fetches the full switch config and returns a single port by
// number (1-based). Returns ErrNotFound if the port doesn't exist (e.g.,
// out-of-range index for the switch model).
func (c *Client) GetSwitchPort(ctx context.Context, siteID, mac string, port int) (*SwitchPort, error) {
	cfg, err := c.GetSwitchConfig(ctx, siteID, mac)
	if err != nil {
		return nil, fmt.Errorf("getting switch config for port lookup: %w", err)
	}
	for i := range cfg.Ports {
		if cfg.Ports[i].Port == port {
			p := &cfg.Ports[i]
			// The switch config only carries the live `speed`. The configured
			// linkSpeed/duplex live on the per-port detail endpoint. Best
			// effort: without it the configured fields stay nil and callers
			// fall back to prior state.
			if resp, derr := c.doSiteRequest(ctx, siteID, http.MethodGet, fmt.Sprintf("/switches/%s/ports/%d", mac, port), nil); derr == nil {
				var detail struct {
					LinkSpeed *int `json:"linkSpeed"`
					Duplex    *int `json:"duplex"`
				}
				if json.Unmarshal(resp.Result, &detail) == nil {
					p.LinkSpeed, p.Duplex = detail.LinkSpeed, detail.Duplex
				}
			}
			return p, nil
		}
	}
	return nil, fmt.Errorf("port %d not found on switch %s (switch has %d ports)", port, mac, len(cfg.Ports))
}

// UpdateSwitchServiceConfig updates switch service settings via PUT /switches/{mac}/config/service.
// The ES series path is determined from the "es" field in the raw GET response,
// consistent with UpdateSwitchConfig.
func (c *Client) UpdateSwitchServiceConfig(ctx context.Context, siteID, mac string, isES bool, config *SwitchServiceConfig) error {
	var path string
	if isES {
		path = fmt.Sprintf("/switches/es/%s/config/service", mac)
	} else {
		path = fmt.Sprintf("/switches/%s/config/service", mac)
	}
	_, err := c.doSiteRequest(ctx, siteID, http.MethodPut, path, config)
	return err
}

// --- Firewall ACL Rules ---

// ACLDirection specifies which traffic directions an ACL applies to.
// WanInIDs and VpnInIDs must serialize as [] (never omitted) to satisfy the
// controller's schema validation.
type ACLDirection struct {
	WanInIDs []string `json:"wanInIds"`
	VpnInIDs []string `json:"vpnInIds"`
	LanToWan bool     `json:"lanToWan"`
	LanToLan bool     `json:"lanToLan"`
}

// ACLRule represents a firewall ACL rule.
// CustomAclOsws, CustomAclStacks, and CustomAclDevices must serialize as []
// (never omitted) to satisfy the controller's schema validation.
type ACLRule struct {
	ID               string       `json:"id,omitempty"`
	Name             string       `json:"name"`
	Type             int          `json:"type"`            // 0=gateway, 1=switch, 2=eap
	Index            int          `json:"index,omitempty"` // rule ordering (first-match-wins)
	Status           bool         `json:"status"`          // enabled/disabled
	Policy           int          `json:"policy"`          // 0=deny, 1=permit
	Protocols        []int        `json:"protocols"`       // 6=TCP, 17=UDP, 1=ICMP, 256=any
	SourceType       int          `json:"sourceType"`      // 0=network, 1=ip_group
	SourceIDs        []string     `json:"sourceIds"`
	DestinationType  int          `json:"destinationType"` // 0=network, 1=ip_group
	DestinationIDs   []string     `json:"destinationIds"`
	Direction        ACLDirection `json:"direction"`
	StateMode        int          `json:"stateMode,omitempty"` // 0=auto (stateful)
	BiDirectional    bool         `json:"biDirectional,omitempty"`
	IPSec            int          `json:"ipSec,omitempty"`
	Syslog           bool         `json:"syslog,omitempty"`
	Resource         int          `json:"resource,omitempty"`
	CustomAclOsws    []string     `json:"customAclOsws"`
	CustomAclStacks  []string     `json:"customAclStacks"`
	CustomAclDevices []string     `json:"customAclDevices"`
}

// normalizeACLRule ensures nil slices that must serialize as [] are initialized
// to empty (non-nil) slices before marshaling.
// SourceIDs / DestinationIDs must be [] (not null) even for "any" rules;
// the controller rejects null with -33609 "Choose the source and destination".
func normalizeACLRule(rule *ACLRule) {
	if rule.SourceIDs == nil {
		rule.SourceIDs = []string{}
	}
	if rule.DestinationIDs == nil {
		rule.DestinationIDs = []string{}
	}
	if rule.CustomAclOsws == nil {
		rule.CustomAclOsws = []string{}
	}
	if rule.CustomAclStacks == nil {
		rule.CustomAclStacks = []string{}
	}
	if rule.CustomAclDevices == nil {
		rule.CustomAclDevices = []string{}
	}
	if rule.Direction.WanInIDs == nil {
		rule.Direction.WanInIDs = []string{}
	}
	if rule.Direction.VpnInIDs == nil {
		rule.Direction.VpnInIDs = []string{}
	}
}

// ACLListResult wraps the paginated ACL list response with metadata.
type ACLListResult struct {
	TotalRows          int       `json:"totalRows"`
	CurrentPage        int       `json:"currentPage"`
	CurrentSize        int       `json:"currentSize"`
	Data               []ACLRule `json:"data"`
	ACLDisable         bool      `json:"aclDisable"`
	SupportVPN         bool      `json:"supportVpn"`
	SupportLanToLan    bool      `json:"supportLanToLan"`
	SupportOsgMgtPage  bool      `json:"supportOsgMgtPage"`
	SupportIPv6        bool      `json:"supportIpv6"`
	SupportCountry     bool      `json:"supportCountry"`
	SupportWireless    bool      `json:"supportWireless"`
	SupportDomainGroup bool      `json:"supportDomainGroup"`
	SupportSyslog      bool      `json:"supportSyslog"`
	SupportNot         bool      `json:"supportNot"`
	Resource           int       `json:"resource"`
}

// ListACLRules returns all ACL rules of the given type for a site.
// aclType: 0=gateway, 1=switch, 2=eap
func (c *Client) ListACLRules(ctx context.Context, siteID string, aclType int) ([]ACLRule, error) {
	params := fmt.Sprintf("&type=%d&currentPage=1&currentPageSize=100", aclType)
	resp, err := c.doSiteRequestWithParams(ctx, siteID, http.MethodGet, "/setting/firewall/acls", params, nil)
	if err != nil {
		return nil, err
	}

	var listResult ACLListResult
	if err := json.Unmarshal(resp.Result, &listResult); err != nil {
		return nil, fmt.Errorf("decoding ACL list: %w", err)
	}
	return listResult.Data, nil
}

// GetACLRule returns a single ACL rule by ID (found by listing all rules of the type).
func (c *Client) GetACLRule(ctx context.Context, siteID, ruleID string, aclType int) (*ACLRule, error) {
	rules, err := c.ListACLRules(ctx, siteID, aclType)
	if err != nil {
		return nil, err
	}
	for _, r := range rules {
		if r.ID == ruleID {
			return &r, nil
		}
	}
	return nil, fmt.Errorf("ACL rule %q not found", ruleID)
}

// CreateACLRule creates a new ACL rule.
// The Omada controller response varies by version:
//   - v6.x live: bare string ID (or empty string) — not a full ACLRule object.
//   - Some versions: full ACLRule object.
//
// Strategy (mirrors CreateIPGroup):
//  1. Empty result → list all rules and match by name.
//  2. String ID    → GetACLRule (list+match by id) to return the full rule.
//  3. Full object  → return it directly (legacy/future-proof path).
func (c *Client) CreateACLRule(ctx context.Context, siteID string, rule *ACLRule) (*ACLRule, error) {
	normalizeACLRule(rule)
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPost, "/setting/firewall/acls", rule)
	if err != nil {
		return nil, err
	}

	// Empty result path: controller returned no id.
	// List all rules of this type and match by name.
	if isEmptyResult(resp.Result) {
		rules, err := c.ListACLRules(ctx, siteID, rule.Type)
		if err != nil {
			return nil, fmt.Errorf("listing ACL rules after create (no id in response): %w", err)
		}
		for i := range rules {
			if rules[i].Name == rule.Name {
				return &rules[i], nil
			}
		}
		return nil, fmt.Errorf("ACL rule %q not found after create", rule.Name)
	}

	// Try to unmarshal result as a string ID (the live v6 API response shape).
	var ruleID string
	if err := json.Unmarshal(resp.Result, &ruleID); err == nil && ruleID != "" {
		// String-id path: fetch the full rule by id (list + match).
		return c.GetACLRule(ctx, siteID, ruleID, rule.Type)
	}

	// Full-object path: controller returned a complete ACLRule (legacy/future).
	var created ACLRule
	if err := json.Unmarshal(resp.Result, &created); err != nil {
		return nil, fmt.Errorf("decoding created ACL rule: %w", err)
	}
	return &created, nil
}

// UpdateACLRule updates an existing ACL rule via PUT.
// The v6/ER707 controller returns -1600 ("Unsupported request path") for PATCH
// on ACL endpoints; PUT is the correct verb per the UI-observed API contract.
func (c *Client) UpdateACLRule(ctx context.Context, siteID, ruleID string, rule *ACLRule) (*ACLRule, error) {
	normalizeACLRule(rule)
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPut, fmt.Sprintf("/setting/firewall/acls/%s", ruleID), rule)
	if err != nil {
		return nil, err
	}
	if isEmptyResult(resp.Result) {
		return c.GetACLRule(ctx, siteID, ruleID, rule.Type)
	}
	var updated ACLRule
	if err := json.Unmarshal(resp.Result, &updated); err != nil {
		return nil, fmt.Errorf("decoding updated ACL rule: %w", err)
	}
	return &updated, nil
}

// DeleteACLRule deletes an ACL rule.
func (c *Client) DeleteACLRule(ctx context.Context, siteID, ruleID string) error {
	_, err := c.doSiteRequest(ctx, siteID, http.MethodDelete, fmt.Sprintf("/setting/firewall/acls/%s", ruleID), nil)
	return err
}

// ModifyACLIndex reorders ACL rules by submitting a map of rule-ID → position
// index. aclType: 0=gateway, 1=switch, 2=eap.
// Endpoint: POST /api/v2/sites/{site}/cmd/acls/modifyIndex
func (c *Client) ModifyACLIndex(ctx context.Context, siteID string, aclType int, indexes map[string]int) error {
	body := struct {
		Indexes map[string]int `json:"indexes"`
		Type    int            `json:"type"`
	}{
		Indexes: indexes,
		Type:    aclType,
	}
	_, err := c.doSiteRequest(ctx, siteID, http.MethodPost, "/cmd/acls/modifyIndex", body)
	return err
}

// --- IP Groups ---

// SplitCIDR parses a CIDR-or-bare-IP string into a bare IP address and integer
// prefix length. A bare host address (no "/" suffix) yields mask 32.
// Returns an error if the string is not a valid IP or CIDR.
//
// Examples:
//
//	"10.10.50.0/24"  → ("10.10.50.0", 24, nil)
//	"10.10.70.98"    → ("10.10.70.98", 32, nil)
//	"not-an-ip"      → ("", 0, error)
func SplitCIDR(cidrOrIP string) (string, int, error) {
	// Try parsing as CIDR first (e.g. "10.10.50.0/24").
	ip, ipNet, err := net.ParseCIDR(cidrOrIP)
	if err == nil {
		ones, _ := ipNet.Mask.Size()
		// ParseCIDR masks the host bits; use the original parsed IP (host addr).
		return ip.String(), ones, nil
	}
	// Fall back to bare IP (no prefix → mask 32).
	parsed := net.ParseIP(cidrOrIP)
	if parsed == nil {
		return "", 0, fmt.Errorf("invalid IP or CIDR: %q", cidrOrIP)
	}
	return parsed.String(), 32, nil
}

// IPGroupEntry represents a single IP entry within an IP group using the v6
// wire shape: bare IP address + integer mask (not a CIDR string) + description.
type IPGroupEntry struct {
	IP          string   `json:"ip"`
	Mask        int      `json:"mask"`
	Description string   `json:"description"`
	PortList    []string `json:"portList,omitempty"` // port numbers/ranges (e.g. "80", "7000-7100")
}

// ipGroupWire is the v6 wire body for create/update. It includes all envelope
// fields that the ER707 controller requires even when null.
type ipGroupWire struct {
	Name           string         `json:"name"`
	Type           int            `json:"type"`
	IPList         []IPGroupEntry `json:"ipList"`
	IPv6List       interface{}    `json:"ipv6List"`
	MACAddressList interface{}    `json:"macAddressList"`
	PortList       interface{}    `json:"portList"`
	CountryList    interface{}    `json:"countryList"`
	Description    string         `json:"description"`
	PortType       interface{}    `json:"portType"`
	PortMaskList   interface{}    `json:"portMaskList"`
	DomainNamePort interface{}    `json:"domainNamePort"`
	OUIList        interface{}    `json:"ouiList"`
	Count          int            `json:"count"`
}

// IPGroup represents an IP/Port group used in ACL rules.
// The v6/ER707 controller uses "groupId" (not "id") as the field name in GET
// responses for /setting/profiles/groups.
type IPGroup struct {
	ID     string         `json:"groupId,omitempty"`
	Name   string         `json:"name"`
	Type   int            `json:"type"` // 0=IP-only, 1=IP/Port group
	IPList []IPGroupEntry `json:"ipList"`
}

// toWire converts an IPGroup to the v6 wire shape with null envelope fields.
func (g *IPGroup) toWire() *ipGroupWire {
	return &ipGroupWire{
		Name:           g.Name,
		Type:           g.Type,
		IPList:         g.IPList,
		IPv6List:       nil,
		MACAddressList: nil,
		PortList:       nil,
		CountryList:    nil,
		Description:    "",
		PortType:       nil,
		PortMaskList:   nil,
		DomainNamePort: nil,
		OUIList:        nil,
		Count:          0,
	}
}

// ListIPGroups returns all IP groups for a site.
// Note: requires a gateway device adopted into the site.
// Endpoint: GET /setting/profiles/groups (v6/ER707 path).
func (c *Client) ListIPGroups(ctx context.Context, siteID string) ([]IPGroup, error) {
	resp, err := c.doSiteRequestWithParams(ctx, siteID, http.MethodGet, "/setting/profiles/groups", "&currentPage=1&currentPageSize=100", nil)
	if err != nil {
		return nil, err
	}
	var groups []IPGroup
	if err := decodePaginatedData(resp.Result, &groups); err != nil {
		return nil, fmt.Errorf("decoding IP groups: %w", err)
	}
	return groups, nil
}

// GetIPGroup returns a single IP group by ID. Returns an error wrapping
// ErrNotFound when the group is absent from the controller, allowing callers
// to detect drift via errors.Is(err, ErrNotFound).
func (c *Client) GetIPGroup(ctx context.Context, siteID, groupID string) (*IPGroup, error) {
	groups, err := c.ListIPGroups(ctx, siteID)
	if err != nil {
		return nil, err
	}
	for _, g := range groups {
		if g.ID == groupID {
			return &g, nil
		}
	}
	return nil, fmt.Errorf("IP group %q: %w", groupID, ErrNotFound)
}

// CreateIPGroup creates a new IP group.
// Endpoint: POST /setting/profiles/groups (v6/ER707 path).
// The request body uses the v6 wire shape with explicit null envelope fields.
// The v6/ER707 controller returns the new group ID as a bare string (not an
// object), so we unmarshal as string first and re-fetch via GetIPGroup —
// mirroring the CreateMDNSRule/CreateNetwork pattern.
func (c *Client) CreateIPGroup(ctx context.Context, siteID string, group *IPGroup) (*IPGroup, error) {
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPost, "/setting/profiles/groups", group.toWire())
	if err != nil {
		return nil, err
	}

	// The API returns the new group ID as a quoted string, not a full object.
	var groupID string
	if err := json.Unmarshal(resp.Result, &groupID); err != nil {
		return nil, fmt.Errorf("decoding created IP group ID: %w", err)
	}

	// Fetch the full group by listing + filtering.
	return c.GetIPGroup(ctx, siteID, groupID)
}

// ipGroupPath is the single owner of the per-group endpoint path
// /setting/profiles/groups/{groupType}/{id}. The controller rejects the path
// without the {groupType} segment with -1600 "Unsupported request path", so
// every operation that addresses one group must build its path here.
func ipGroupPath(groupType int, groupID string) string {
	return fmt.Sprintf("/setting/profiles/groups/%d/%s", groupType, groupID)
}

// UpdateIPGroup updates an existing IP group via PATCH.
// Endpoint: PATCH /setting/profiles/groups/{groupType}/{id}.
// groupType is the type of the existing group (read from state), not the type
// of the new body.
// Contract source: the controller web UI bundle edits a group with
// edit: `/setting/profiles/groups/${type}/${groupId}` and method "patch".
// PUT on this path is rejected with -1600 "Unsupported request path". Do not
// copy the PUT used by UpdateACLRule: verbs are per resource, not shared.
func (c *Client) UpdateIPGroup(ctx context.Context, siteID string, groupType int, groupID string, group *IPGroup) (*IPGroup, error) {
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPatch, ipGroupPath(groupType, groupID), group.toWire())
	if err != nil {
		return nil, err
	}
	if isEmptyResult(resp.Result) {
		return c.GetIPGroup(ctx, siteID, groupID)
	}
	var updated IPGroup
	if err := json.Unmarshal(resp.Result, &updated); err != nil {
		return nil, fmt.Errorf("decoding updated IP group: %w", err)
	}
	return &updated, nil
}

// DeleteIPGroup deletes an IP group.
// Endpoint: DELETE /setting/profiles/groups/{groupType}/{id} (v6/ER707 path).
// The {groupType} segment is required by the controller; omitting it returns
// -1600 "Unsupported request path". This provider only manages type-0
// (IP-only) groups, but the parameter is explicit so callers can pass the
// value read from state rather than hardcoding a constant.
func (c *Client) DeleteIPGroup(ctx context.Context, siteID string, groupType int, groupID string) error {
	_, err := c.doSiteRequest(ctx, siteID, http.MethodDelete, ipGroupPath(groupType, groupID), nil)
	return err
}

// --- mDNS Reflector ---

// MDNSNetworkSetting holds the network references for an mDNS rule.
// For OSG (gateway) rules, the key is "osg"; for AP rules, the key is "ap".
type MDNSNetworkSetting struct {
	ProfileIDs      []string `json:"profileIds"`      // built-in service profiles (e.g. "buildIn-1" = AirPlay)
	ServiceNetworks []string `json:"serviceNetworks"` // network IDs where services are provided
	ClientNetworks  []string `json:"clientNetworks"`  // network IDs where clients discover services
}

// MDNSRule represents an mDNS reflector rule.
type MDNSRule struct {
	ID       string              `json:"id,omitempty"`
	Name     string              `json:"name"`
	Status   bool                `json:"status"`
	Type     int                 `json:"type"`          // 0=AP, 1=OSG (gateway)
	OSG      *MDNSNetworkSetting `json:"osg,omitempty"` // present when type=1
	AP       *MDNSNetworkSetting `json:"ap,omitempty"`  // present when type=0
	Resource int                 `json:"resource,omitempty"`
}

// MDNSListResult wraps the paginated mDNS list response with metadata.
type MDNSListResult struct {
	TotalRows    int        `json:"totalRows"`
	CurrentPage  int        `json:"currentPage"`
	CurrentSize  int        `json:"currentSize"`
	Data         []MDNSRule `json:"data"`
	APRuleNum    int        `json:"apRuleNum"`
	OSGRuleNum   int        `json:"osgRuleNum"`
	APRuleLimit  int        `json:"apRuleLimit"`
	OSGRuleLimit int        `json:"osgRuleLimit"`
}

// ListMDNSRules returns all mDNS reflector rules for a site.
func (c *Client) ListMDNSRules(ctx context.Context, siteID string) ([]MDNSRule, error) {
	resp, err := c.doSiteRequestWithParams(ctx, siteID, http.MethodGet, "/setting/service/mdns", "&currentPage=1&currentPageSize=100", nil)
	if err != nil {
		return nil, err
	}

	var listResult MDNSListResult
	if err := json.Unmarshal(resp.Result, &listResult); err != nil {
		return nil, fmt.Errorf("decoding mDNS list: %w", err)
	}
	return listResult.Data, nil
}

// GetMDNSRule returns a single mDNS rule by ID (found by listing all rules).
// The Omada 6.x API does not support GET by individual mDNS rule ID.
func (c *Client) GetMDNSRule(ctx context.Context, siteID, ruleID string) (*MDNSRule, error) {
	rules, err := c.ListMDNSRules(ctx, siteID)
	if err != nil {
		return nil, err
	}
	for _, r := range rules {
		if r.ID == ruleID {
			return &r, nil
		}
	}
	return nil, fmt.Errorf("mDNS rule %q not found", ruleID)
}

// CreateMDNSRule creates a new mDNS reflector rule.
// The API returns the created rule ID as a plain string, not a full rule object.
func (c *Client) CreateMDNSRule(ctx context.Context, siteID string, rule *MDNSRule) (*MDNSRule, error) {
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodPost, "/setting/service/mdns", rule)
	if err != nil {
		return nil, err
	}

	// The API returns the rule ID as a quoted string, not a JSON object.
	var ruleID string
	if err := json.Unmarshal(resp.Result, &ruleID); err != nil {
		return nil, fmt.Errorf("decoding created mDNS rule ID: %w", err)
	}

	// Fetch the full rule by listing + filtering.
	return c.GetMDNSRule(ctx, siteID, ruleID)
}

// UpdateMDNSRule updates an existing mDNS reflector rule.
// The Omada 6.x API uses PUT (not PATCH) for mDNS rules.
func (c *Client) UpdateMDNSRule(ctx context.Context, siteID, ruleID string, rule *MDNSRule) (*MDNSRule, error) {
	_, err := c.doSiteRequest(ctx, siteID, http.MethodPut, fmt.Sprintf("/setting/service/mdns/%s", ruleID), rule)
	if err != nil {
		return nil, err
	}

	// PUT returns empty success; re-fetch via list.
	return c.GetMDNSRule(ctx, siteID, ruleID)
}

// DeleteMDNSRule deletes an mDNS reflector rule.
func (c *Client) DeleteMDNSRule(ctx context.Context, siteID, ruleID string) error {
	_, err := c.doSiteRequest(ctx, siteID, http.MethodDelete, fmt.Sprintf("/setting/service/mdns/%s", ruleID), nil)
	return err
}

// ====================================================================
// SAML Identity Provider (IdP) Connections
// ====================================================================

// SAMLIdP represents a SAML identity provider connection.
type SAMLIdP struct {
	IdpID       string `json:"idpId"`
	OmadacID    string `json:"omadacId,omitempty"`
	IdpName     string `json:"idpName"`
	Description string `json:"description,omitempty"`
	ConfMethod  int    `json:"confMethod"`
	EntityID    string `json:"entityId"`
	LoginURL    string `json:"loginUrl"`
	X509Cert    string `json:"x509Certificate"`
	EntityURL   string `json:"entityUrl,omitempty"`
	SignOnURL   string `json:"signOnUrl,omitempty"`
}

// SAMLIdPCreateRequest is the payload for creating/updating a SAML IdP.
type SAMLIdPCreateRequest struct {
	IdpName     string `json:"idpName"`
	Description string `json:"description,omitempty"`
	ConfMethod  int    `json:"confMethod"`
	EntityID    string `json:"entityId"`
	LoginURL    string `json:"loginUrl"`
	X509Cert    string `json:"x509Certificate"`
}

// ListSAMLIdPs returns all SAML identity provider connections.
func (c *Client) ListSAMLIdPs(ctx context.Context) ([]SAMLIdP, error) {
	resp, err := c.doGlobalRequest(ctx, http.MethodGet, "/idps", "&currentPage=1&currentPageSize=100", nil)
	if err != nil {
		return nil, err
	}
	var idps []SAMLIdP
	if err := decodePaginatedData(resp.Result, &idps); err != nil {
		return nil, fmt.Errorf("decoding SAML IdPs: %w", err)
	}
	return idps, nil
}

// GetSAMLIdP returns a single SAML IdP by ID.
// The GET-by-ID endpoint is not supported (-1600), so we list all and filter.
func (c *Client) GetSAMLIdP(ctx context.Context, idpID string) (*SAMLIdP, error) {
	idps, err := c.ListSAMLIdPs(ctx)
	if err != nil {
		return nil, err
	}
	for _, idp := range idps {
		if idp.IdpID == idpID {
			return &idp, nil
		}
	}
	return nil, fmt.Errorf("SAML IdP %q not found", idpID)
}

// CreateSAMLIdP creates a new SAML identity provider connection.
// confMethod is always set to 2 (Manual).
// Returns the created IdP (fetched via list+filter since POST returns minimal data).
func (c *Client) CreateSAMLIdP(ctx context.Context, req *SAMLIdPCreateRequest) (*SAMLIdP, error) {
	req.ConfMethod = 2
	_, err := c.doGlobalRequest(ctx, http.MethodPost, "/idps", "", req)
	if err != nil {
		return nil, err
	}

	// POST doesn't return the new ID reliably; list all and match by name.
	idps, err := c.ListSAMLIdPs(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing SAML IdPs after create: %w", err)
	}
	for _, idp := range idps {
		if idp.IdpName == req.IdpName {
			return &idp, nil
		}
	}
	return nil, fmt.Errorf("SAML IdP %q not found after creation", req.IdpName)
}

// UpdateSAMLIdP updates an existing SAML IdP via PUT (full replace).
func (c *Client) UpdateSAMLIdP(ctx context.Context, idpID string, req *SAMLIdPCreateRequest) (*SAMLIdP, error) {
	req.ConfMethod = 2
	_, err := c.doGlobalRequest(ctx, http.MethodPut, fmt.Sprintf("/idps/%s", idpID), "", req)
	if err != nil {
		return nil, err
	}

	// Re-fetch via list+filter.
	return c.GetSAMLIdP(ctx, idpID)
}

// DeleteSAMLIdP deletes a SAML identity provider connection.
func (c *Client) DeleteSAMLIdP(ctx context.Context, idpID string) error {
	_, err := c.doGlobalRequest(ctx, http.MethodDelete, fmt.Sprintf("/idps/%s", idpID), "", nil)
	return err
}

// ====================================================================
// SAML Roles (External User Groups)
// ====================================================================

// SAMLRoleSite represents a site reference in a SAML role.
type SAMLRoleSite struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// SAMLRoleSitePrivilege represents the site privilege configuration.
type SAMLRoleSitePrivilege struct {
	SiteType    int            `json:"siteType"`
	Sites       []SAMLRoleSite `json:"sites"`
	ServiceType int            `json:"serviceType"`
}

// SAMLRoleSitePrivilegeCreate is used in create/update requests where sites
// are specified as plain string IDs.
type SAMLRoleSitePrivilegeCreate struct {
	SiteType    int      `json:"siteType"`
	Sites       []string `json:"sites"`
	ServiceType int      `json:"serviceType"`
}

// SAMLRole represents a SAML external user group (role mapping).
type SAMLRole struct {
	ID              string                  `json:"id"`
	OmadacID        string                  `json:"omadacId,omitempty"`
	UserGroupName   string                  `json:"userGroupName"`
	RoleID          string                  `json:"roleId"`
	RoleName        string                  `json:"roleName,omitempty"`
	RoleType        int                     `json:"roleType,omitempty"`
	SitePrivileges  []SAMLRoleSitePrivilege `json:"sitePrivileges,omitempty"`
	TemporaryEnable bool                    `json:"temporaryEnable"`
	StartTime       int64                   `json:"startTime"`
	EndTime         int64                   `json:"endTime"`
}

// SAMLRoleCreateRequest is the payload for creating/updating a SAML role.
type SAMLRoleCreateRequest struct {
	UserGroupName   string                        `json:"userGroupName"`
	RoleID          string                        `json:"roleId"`
	TemporaryEnable bool                          `json:"temporaryEnable"`
	StartTime       int64                         `json:"startTime"`
	EndTime         int64                         `json:"endTime"`
	SitePrivileges  []SAMLRoleSitePrivilegeCreate `json:"sitePrivileges"`
}

// ListSAMLRoles returns all SAML external user groups.
func (c *Client) ListSAMLRoles(ctx context.Context) ([]SAMLRole, error) {
	resp, err := c.doGlobalRequest(ctx, http.MethodGet, "/extendUserGroups", "&currentPage=1&currentPageSize=100", nil)
	if err != nil {
		return nil, err
	}
	var roles []SAMLRole
	if err := decodePaginatedData(resp.Result, &roles); err != nil {
		return nil, fmt.Errorf("decoding SAML roles: %w", err)
	}
	return roles, nil
}

// GetSAMLRole returns a single SAML role by ID.
// The Omada API does not support GET /extendUserGroups/{id}, so we list all
// roles and filter by ID.
func (c *Client) GetSAMLRole(ctx context.Context, roleID string) (*SAMLRole, error) {
	roles, err := c.ListSAMLRoles(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing SAML roles to find %s: %w", roleID, err)
	}
	for _, r := range roles {
		if r.ID == roleID {
			return &r, nil
		}
	}
	return nil, fmt.Errorf("SAML role %s not found", roleID)
}

// CreateSAMLRole creates a new SAML external user group.
func (c *Client) CreateSAMLRole(ctx context.Context, req *SAMLRoleCreateRequest) (*SAMLRole, error) {
	resp, err := c.doGlobalRequest(ctx, http.MethodPost, "/extendUserGroups", "", req)
	if err != nil {
		return nil, err
	}

	// POST returns the new ID.
	var roleID string
	if err := json.Unmarshal(resp.Result, &roleID); err != nil {
		// Some endpoints return the object directly; try fetching by listing.
		roles, listErr := c.ListSAMLRoles(ctx)
		if listErr != nil {
			return nil, fmt.Errorf("decoding created SAML role ID: %w", err)
		}
		for _, r := range roles {
			if r.UserGroupName == req.UserGroupName {
				return &r, nil
			}
		}
		return nil, fmt.Errorf("SAML role %q not found after creation", req.UserGroupName)
	}

	return c.GetSAMLRole(ctx, roleID)
}

// UpdateSAMLRole updates an existing SAML role via PUT (full replace).
func (c *Client) UpdateSAMLRole(ctx context.Context, roleID string, req *SAMLRoleCreateRequest) (*SAMLRole, error) {
	_, err := c.doGlobalRequest(ctx, http.MethodPut, fmt.Sprintf("/extendUserGroups/%s", roleID), "", req)
	if err != nil {
		return nil, err
	}

	return c.GetSAMLRole(ctx, roleID)
}

// DeleteSAMLRole deletes a SAML external user group.
func (c *Client) DeleteSAMLRole(ctx context.Context, roleID string) error {
	_, err := c.doGlobalRequest(ctx, http.MethodDelete, fmt.Sprintf("/extendUserGroups/%s", roleID), "", nil)
	return err
}

// ControllerCertificate holds certificate metadata.
type ControllerCertificate struct {
	CertID      string `json:"cerId,omitempty"`
	KeyID       string `json:"keyId,omitempty"`
	CertName    string `json:"certName,omitempty"`
	SubjectName string `json:"subjectName,omitempty"`
	IssuedTo    string `json:"issuedTo,omitempty"`
	IssuedBy    string `json:"issuedBy,omitempty"`
	NotBefore   int64  `json:"notBefore,omitempty"`
	NotAfter    int64  `json:"notAfter,omitempty"`
	Serial      string `json:"serial,omitempty"`
	Fingerprint string `json:"fingerprint,omitempty"`
	KeySize     int    `json:"keySize,omitempty"`
}

// UploadCertificateResponse holds the response when uploading a certificate or key.
type UploadCertificateResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// UploadCertificate uploads a PEM-encoded certificate file to the controller.
// The controller stores it and returns a certificate ID.
func (c *Client) UploadCertificate(ctx context.Context, certPEM []byte, fileName string) (string, error) {
	if c.readOnly {
		return "", ErrReadOnly
	}

	if err := c.ensureAuth(ctx); err != nil {
		return "", err
	}

	url := fmt.Sprintf("%s/%s/api/v2/files/controller/certificate", c.baseURL, c.omadacID)

	// Create multipart form data
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	// Add the certificate file
	part, err := writer.CreateFormFile("file", fileName)
	if err != nil {
		return "", fmt.Errorf("creating form file: %w", err)
	}
	if _, err := part.Write(certPEM); err != nil {
		return "", fmt.Errorf("writing cert to form: %w", err)
	}

	// Add metadata field (empty or minimal JSON)
	if err := writer.WriteField("data", "{}"); err != nil {
		return "", fmt.Errorf("writing form field: %w", err)
	}

	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("closing multipart writer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
	if err != nil {
		return "", fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Csrf-Token", c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("uploading certificate: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("reading response: %w", err)
	}

	var apiResp APIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return "", fmt.Errorf("parsing response: %w", err)
	}

	if apiResp.ErrorCode != 0 {
		return "", fmt.Errorf("upload failed: errorCode=%d, msg=%s", apiResp.ErrorCode, apiResp.Msg)
	}

	var uploadResp UploadCertificateResponse
	if err := json.Unmarshal(apiResp.Result, &uploadResp); err != nil {
		return "", fmt.Errorf("parsing upload response: %w", err)
	}

	return uploadResp.ID, nil
}

// UploadKey uploads a PEM-encoded private key file to the controller.
// The controller stores it and returns a key ID.
func (c *Client) UploadKey(ctx context.Context, keyPEM []byte, fileName string) (string, error) {
	if c.readOnly {
		return "", ErrReadOnly
	}

	if err := c.ensureAuth(ctx); err != nil {
		return "", err
	}

	url := fmt.Sprintf("%s/%s/api/v2/files/controller/key", c.baseURL, c.omadacID)

	// Create multipart form data
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	// Add the key file
	part, err := writer.CreateFormFile("file", fileName)
	if err != nil {
		return "", fmt.Errorf("creating form file: %w", err)
	}
	if _, err := part.Write(keyPEM); err != nil {
		return "", fmt.Errorf("writing key to form: %w", err)
	}

	// Add metadata field (empty or minimal JSON)
	if err := writer.WriteField("data", "{}"); err != nil {
		return "", fmt.Errorf("writing form field: %w", err)
	}

	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("closing multipart writer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
	if err != nil {
		return "", fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Csrf-Token", c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("uploading key: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("reading response: %w", err)
	}

	var apiResp APIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return "", fmt.Errorf("parsing response: %w", err)
	}

	if apiResp.ErrorCode != 0 {
		return "", fmt.Errorf("upload failed: errorCode=%d, msg=%s", apiResp.ErrorCode, apiResp.Msg)
	}

	var uploadResp UploadCertificateResponse
	if err := json.Unmarshal(apiResp.Result, &uploadResp); err != nil {
		return "", fmt.Errorf("parsing upload response: %w", err)
	}

	return uploadResp.ID, nil
}

// ActivateCertificate activates the certificate on the controller.
// This sends a PATCH to /controller/setting with the certificate and key IDs.
type CertificateSettings struct {
	CertID string `json:"cerId"`
	KeyID  string `json:"keyId"`
}

type ControllerSettingUpdate struct {
	CertID string `json:"cerId"`
	KeyID  string `json:"keyId"`
}

// ActivateCertificate applies the certificate configuration to the controller.
func (c *Client) ActivateCertificate(ctx context.Context, certID, keyID string) error {
	if c.readOnly {
		return ErrReadOnly
	}

	updateReq := ControllerSettingUpdate{
		CertID: certID,
		KeyID:  keyID,
	}

	_, err := c.doGlobalRequest(ctx, http.MethodPatch, "/controller/setting", "", updateReq)
	return err
}

// GetControllerCertificate retrieves the current certificate configuration.
// Note: The Omada API doesn't have a direct "get certificate" endpoint.
// This method queries the controller/setting to determine the current cert/key IDs.
type ControllerSetting struct {
	CertID string `json:"cerId"`
	KeyID  string `json:"keyId"`
}

// GetControllerCertificateSetting retrieves the currently active certificate and key IDs.
func (c *Client) GetControllerCertificateSetting(ctx context.Context) (*ControllerSetting, error) {
	resp, err := c.doGlobalRequest(ctx, http.MethodGet, "/controller/setting", "", nil)
	if err != nil {
		return nil, err
	}

	var setting ControllerSetting
	if err := json.Unmarshal(resp.Result, &setting); err != nil {
		return nil, fmt.Errorf("decoding controller setting: %w", err)
	}

	return &setting, nil
}

// ============================================================================
// Gateway Ports
// ============================================================================
//
// Gateway port info is exposed via /setting/wan/networks. Each port has a
// stable UUID that can be passed to omada_network's interfaceIds field to
// bind a network to that physical/logical port.

// GatewayPort represents a single gateway WAN/LAN port.
type GatewayPort struct {
	PortUUID        string   `json:"portUuid"`
	PortName        string   `json:"portName"`
	Type            int      `json:"type"`
	Mode            int      `json:"mode"`
	LanNetworkNames []string `json:"lanNetworkNames"`
	SupportVPN      bool     `json:"supportVpn,omitempty"`
	SupportIPTV     bool     `json:"supportIptv,omitempty"`
	Closable        bool     `json:"closable,omitempty"`
	Status          int      `json:"status,omitempty"`
}

// gatewayPortsResult mirrors the shape of /setting/wan/networks response.
type gatewayPortsResult struct {
	OmadacID    string `json:"omadacId"`
	SiteID      string `json:"siteId"`
	Enable      bool   `json:"enable"`
	OsgPortInfo struct {
		PreOsgModel        int           `json:"preOsgModel"`
		WanLanPortSettings []GatewayPort `json:"wanLanPortSettings"`
	} `json:"osgPortInfo"`
}

// ListGatewayPorts returns the list of WAN/LAN ports configurable on the
// site's gateway. Works whether or not a gateway is currently adopted —
// returns the controller's port template either way.
func (c *Client) ListGatewayPorts(ctx context.Context, siteID string) ([]GatewayPort, error) {
	resp, err := c.doSiteRequest(ctx, siteID, http.MethodGet, "/setting/wan/networks", nil)
	if err != nil {
		return nil, err
	}

	var result gatewayPortsResult
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		return nil, fmt.Errorf("decoding gateway ports: %w", err)
	}
	if result.OsgPortInfo.WanLanPortSettings == nil {
		return []GatewayPort{}, nil
	}
	return result.OsgPortInfo.WanLanPortSettings, nil
}
