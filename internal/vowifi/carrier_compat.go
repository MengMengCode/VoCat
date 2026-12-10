package vowifi

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	CarrierProfileSchemaVersion = 1
	CarrierProfileStandard      = "standard-3gpp"
	IKEProposalModern           = "modern"
	IKEProposalLegacy           = "legacy-sha1-modp1024"
	IMSProfileStandard          = "standard"
	IMSProfileO2Germany         = "o2-germany"
	IMSProfileATT               = "att"
)

// CarrierProfile contains only interoperability choices that cannot be
// reliably discovered from the SIM or negotiated with the network. All
// protocol layers consume this common result so their carrier handling cannot
// drift into separate MCC/MNC switch statements.
type CarrierProfile struct {
	ID                                 string
	MatchSource                        string
	SubscriberIMSIRewrite              SubscriberIMSIRewrite
	RouteMCC                           string
	RouteMNC                           string
	EPDG                               string
	IKEProposal                        string
	AdvertiseEAPOnly                   bool
	AllowInitialSharedKeyMIC           bool
	AllowSMSWithoutContactConfirmation bool
	IMSRegisterOptions                 IMSRegisterOptions
	IMSTransport                       string
	IMSIdentityProfile                 string
	IMSRegisterProfile                 string
	IMSIPSecMode                       string
	IMSIPSecEncryption                 string
	SMSCenter                          string
	SMSZeroSCTSTimezone                string
	PANIEnabled                        *bool
	PANICountry                        string
	PANINode                           string
	IMSUserAgent                       string
	IMSDialURIScheme                   string
	IMSUserEqPhone                     bool
	IMSVoiceCodecs                     []string
}

// SubscriberIMSIRewrite maps a sponsor/roaming IMSI prefix to the subscriber
// identity prefix used by the carrier's EAP-AKA and IMS backends. The suffix is
// preserved, so the rule remains per-subscriber without storing every IMSI.
type SubscriberIMSIRewrite struct {
	FromPrefix string
	ToPrefix   string
}

// IMSRegisterOptions carries carrier-specific SIP REGISTER header values.
// Pointer fields distinguish "use default" (nil) from "explicitly omit" ("").
type IMSRegisterOptions struct {
	ContactFormat string
	// Empty Contact policies preserve the carrier's existing REGISTER behavior.
	ContactUserSource   string
	InstanceIDFormat    string
	InstanceIDFallback  string
	ExpirySeconds       int
	ContactExtraTags    []string
	SupportedHeader     *string
	AllowHeader         *string
	PPreferredIdentity  bool
	PVisitedNetworkID   string
	PAccessNetworkInfo  *string
	CellularNetworkInfo string
	AcceptContactTags   []string
}

const (
	IMSContactFormatStandard      = "standard"
	IMSContactFormatATT           = "att"
	IMSContactFormatGSMA          = "gsma"
	IMSContactUserPublicIdentity  = "public-identity"
	IMSContactUserStableInstance  = "stable-instance"
	IMSInstanceIDFormatUUID       = "uuid"
	IMSInstanceIDFormatGSMAIMEI   = "gsma-imei"
	IMSInstanceIDFallbackUUID     = "uuid"
	IMSInstanceIDFallbackZeroIMEI = "zero-imei"
)

type carrierProfileDocument struct {
	Version  int                  `json:"version"`
	Profiles []carrierProfileRule `json:"profiles"`
}

type carrierProfileRule struct {
	ID       string                 `json:"id"`
	Match    carrierProfileMatch    `json:"match,omitzero"`
	MatchAny []carrierProfileMatch  `json:"match_any,omitempty"`
	Identity carrierProfileIdentity `json:"identity,omitzero"`
	Route    carrierProfileRoute    `json:"route,omitzero"`
	EPDG     carrierProfileEPDG     `json:"epdg,omitzero"`
	IKE      carrierProfileIKE      `json:"ike,omitzero"`
	IMS      carrierProfileIMS      `json:"ims,omitzero"`
	SMS      carrierProfileSMS      `json:"sms,omitzero"`
}

type carrierProfileSMS struct {
	ZeroSCTSTimezone string `json:"zero_scts_timezone,omitempty"`
}

type carrierProfileIdentity struct {
	SubscriberIMSIRewrite carrierProfileIMSIRewrite `json:"subscriber_imsi_rewrite,omitzero"`
}

type carrierProfileIMSIRewrite struct {
	FromPrefix string `json:"from_prefix,omitempty"`
	ToPrefix   string `json:"to_prefix,omitempty"`
}

type carrierProfileMatch struct {
	HomePLMNs []string `json:"home_plmns,omitempty"`
	// RequireHomePLMN prevents other selectors from matching before SIM home
	// network information is available. Legacy profiles retain their behavior.
	RequireHomePLMN bool `json:"require_home_plmn,omitempty"`
	// RequireICCID keeps sponsor-network matches bound to the actual SIM issuer.
	RequireICCID  bool     `json:"require_iccid,omitempty"`
	IMSIPrefixes  []string `json:"imsi_prefixes,omitempty"`
	ICCIDPrefixes []string `json:"iccid_prefixes,omitempty"`
	SPNs          []string `json:"spns,omitempty"`
	GID1Prefixes  []string `json:"gid1_prefixes,omitempty"`
	GID2Prefixes  []string `json:"gid2_prefixes,omitempty"`
}

type carrierProfileRoute struct {
	MCC string `json:"mcc,omitempty"`
	MNC string `json:"mnc,omitempty"`
}

type carrierProfileEPDG struct {
	Hostname        string   `json:"hostname,omitempty"`
	DNSHosts        []string `json:"dns_hosts,omitempty"`
	DNSClientSubnet string   `json:"dns_client_subnet,omitempty"`
}

type carrierProfileIKE struct {
	Proposal                 string `json:"proposal,omitempty"`
	AdvertiseEAPOnly         *bool  `json:"advertise_eap_only,omitempty"`
	AllowInitialSharedKeyMIC bool   `json:"allow_initial_shared_key_mic,omitempty"`
}

type carrierProfileIMS struct {
	Transport                          string                        `json:"transport,omitempty"`
	IdentityProfile                    string                        `json:"identity_profile,omitempty"`
	RegisterProfile                    string                        `json:"register_profile,omitempty"`
	IPSecMode                          string                        `json:"ipsec_mode,omitempty"`
	IPSecEncryption                    string                        `json:"ipsec_encryption,omitempty"`
	SMSCenter                          string                        `json:"sms_center,omitempty"`
	PANIEnabled                        *bool                         `json:"pani_enabled,omitempty"`
	PANICountry                        string                        `json:"pani_country,omitempty"`
	PANINode                           string                        `json:"pani_node,omitempty"`
	UserAgent                          string                        `json:"user_agent,omitempty"`
	DialURIScheme                      string                        `json:"dial_uri_scheme,omitempty"`
	UserEqPhone                        *bool                         `json:"user_eq_phone,omitempty"`
	VoiceCodecs                        []string                      `json:"voice_codecs,omitempty"`
	RegisterOptions                    carrierProfileRegisterOptions `json:"register_options,omitzero"`
	AllowSMSWithoutContactConfirmation *bool                         `json:"allow_sms_without_contact_confirmation,omitempty"`
}

type carrierProfileRegisterOptions struct {
	ContactFormat       string   `json:"contact_format,omitempty"`
	ContactUserSource   string   `json:"contact_user_source,omitempty"`
	InstanceIDFormat    string   `json:"instance_id_format,omitempty"`
	InstanceIDFallback  string   `json:"instance_id_fallback,omitempty"`
	ExpirySeconds       int      `json:"expiry_seconds,omitempty"`
	ContactExtraTags    []string `json:"contact_extra_tags,omitempty"`
	SupportedHeader     *string  `json:"supported_header,omitempty"`
	AllowHeader         *string  `json:"allow_header,omitempty"`
	PPreferredIdentity  bool     `json:"p_preferred_identity,omitempty"`
	PVisitedNetworkID   string   `json:"p_visited_network_id,omitempty"`
	PAccessNetworkInfo  *string  `json:"p_access_network_info,omitempty"`
	CellularNetworkInfo string   `json:"cellular_network_info,omitempty"`
	AcceptContactTags   []string `json:"accept_contact_tags,omitempty"`
}

//go:embed carrier_profiles.json
var carrierProfilesJSON []byte

// Curated interoperability fixes are separate from the generated bundle data
// so refreshing carrier_profiles.json cannot discard tested overrides.
//
//go:embed carrier_overrides.json
var carrierOverridesJSON []byte

var builtinCarrierProfiles = append(
	mustLoadCarrierProfiles(carrierProfilesJSON),
	mustLoadCarrierProfiles(carrierOverridesJSON)...,
)

var externalCarrierProfiles = struct {
	sync.RWMutex
	rules []carrierProfileRule
}{}

func mustLoadCarrierProfiles(encoded []byte) []carrierProfileRule {
	rules, err := loadCarrierProfiles(encoded)
	if err != nil {
		panic("vowifi: invalid embedded carrier profiles: " + err.Error())
	}
	return rules
}

func loadCarrierProfiles(encoded []byte) ([]carrierProfileRule, error) {
	var document carrierProfileDocument
	if err := json.Unmarshal(encoded, &document); err != nil {
		return nil, err
	}
	if document.Version != CarrierProfileSchemaVersion {
		return nil, fmt.Errorf("unsupported carrier profile version %d", document.Version)
	}
	seen := make(map[string]struct{}, len(document.Profiles))
	for index := range document.Profiles {
		rule := &document.Profiles[index]
		rule.ID = strings.TrimSpace(rule.ID)
		if rule.ID == "" {
			return nil, fmt.Errorf("carrier profile %d ID is empty", index)
		}
		if _, duplicate := seen[rule.ID]; duplicate {
			return nil, errors.New("duplicate carrier profile " + rule.ID)
		}
		seen[rule.ID] = struct{}{}
		if !validCarrierProfileRule(*rule) {
			return nil, errors.New("invalid carrier profile " + rule.ID)
		}
	}
	return document.Profiles, nil
}

// LoadCarrierProfileDirectory replaces the installed profile set with all
// valid JSON documents in dir. A missing directory is an empty set. Profiles
// are sorted by filename; later profiles win only when selector specificity is
// equal, so a broad installed PLMN rule cannot hide a constrained MVNO rule.
func LoadCarrierProfileDirectory(dir string) error {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return errors.New("carrier profile directory is empty")
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		externalCarrierProfiles.Lock()
		externalCarrierProfiles.rules = nil
		externalCarrierProfiles.Unlock()
		return nil
	}
	if err != nil {
		return fmt.Errorf("read carrier profile directory %q: %w", dir, err)
	}
	if len(entries) > 256 {
		return fmt.Errorf("carrier profile directory %q contains %d entries; maximum is 256", dir, len(entries))
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	loaded := make([]carrierProfileRule, 0, len(entries))
	seen := make(map[string]string)
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !strings.EqualFold(filepath.Ext(entry.Name()), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("stat carrier profile %q: %w", path, err)
		}
		if info.Size() > 1<<20 {
			return fmt.Errorf("carrier profile %q exceeds 1 MiB", path)
		}
		file, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open carrier profile %q: %w", path, err)
		}
		encoded, readErr := io.ReadAll(io.LimitReader(file, (1<<20)+1))
		closeErr := file.Close()
		if readErr != nil {
			return fmt.Errorf("read carrier profile %q: %w", path, readErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close carrier profile %q: %w", path, closeErr)
		}
		if len(encoded) > 1<<20 {
			return fmt.Errorf("carrier profile %q exceeds 1 MiB", path)
		}
		rules, err := loadCarrierProfiles(encoded)
		if err != nil {
			return fmt.Errorf("load carrier profile %q: %w", path, err)
		}
		for _, rule := range rules {
			if previous := seen[rule.ID]; previous != "" {
				return fmt.Errorf("carrier profile %q is duplicated in %q and %q", rule.ID, previous, path)
			}
			seen[rule.ID] = path
			loaded = append(loaded, rule)
		}
	}
	externalCarrierProfiles.Lock()
	externalCarrierProfiles.rules = loaded
	externalCarrierProfiles.Unlock()
	return nil
}

func carrierProfilesSnapshot() []carrierProfileRule {
	externalCarrierProfiles.RLock()
	defer externalCarrierProfiles.RUnlock()
	result := make([]carrierProfileRule, 0, len(builtinCarrierProfiles)+len(externalCarrierProfiles.rules))
	result = append(result, builtinCarrierProfiles...)
	result = append(result, externalCarrierProfiles.rules...)
	return result
}

func validCarrierProfileRule(rule carrierProfileRule) bool {
	if !validSMSTimestampTimezone(rule.SMS.ZeroSCTSTimezone) {
		return false
	}
	capacity := len(rule.MatchAny)
	if !emptyCarrierProfileMatch(rule.Match) {
		capacity++
	}
	matches := make([]carrierProfileMatch, 0, capacity)
	if !emptyCarrierProfileMatch(rule.Match) {
		matches = append(matches, rule.Match)
	}
	matches = append(matches, rule.MatchAny...)
	if len(matches) == 0 {
		return false
	}
	for _, match := range matches {
		if emptyCarrierProfileMatch(match) {
			return false
		}
		if match.RequireHomePLMN && len(match.HomePLMNs) == 0 {
			return false
		}
		if match.RequireICCID && len(match.ICCIDPrefixes) == 0 {
			return false
		}
		for _, plmn := range match.HomePLMNs {
			if canonicalPLMNValue(plmn) == "" {
				return false
			}
		}
		for _, prefix := range match.IMSIPrefixes {
			if len(prefix) < 5 || len(prefix) > 18 || !decimalString(prefix) {
				return false
			}
		}
		for _, prefix := range match.ICCIDPrefixes {
			if len(prefix) < 5 || len(prefix) > 22 || !decimalString(prefix) {
				return false
			}
		}
		for _, prefix := range append(append([]string(nil), match.GID1Prefixes...), match.GID2Prefixes...) {
			if len(prefix) < 1 || len(prefix) > 64 || !hexString(prefix) {
				return false
			}
		}
		for _, spn := range match.SPNs {
			if strings.TrimSpace(spn) == "" || len(spn) > 128 {
				return false
			}
		}
	}
	if (rule.Route.MCC == "") != (rule.Route.MNC == "") ||
		(rule.Route.MCC != "" && canonicalPLMN(rule.Route.MCC, rule.Route.MNC) == "") {
		return false
	}
	fromPrefix := strings.TrimSpace(rule.Identity.SubscriberIMSIRewrite.FromPrefix)
	toPrefix := strings.TrimSpace(rule.Identity.SubscriberIMSIRewrite.ToPrefix)
	if (fromPrefix == "") != (toPrefix == "") ||
		(fromPrefix != "" && (len(fromPrefix) < 5 || len(fromPrefix) > 15 || len(fromPrefix) != len(toPrefix) ||
			!decimalString(fromPrefix) || !decimalString(toPrefix))) {
		return false
	}
	if proposal := strings.TrimSpace(rule.IKE.Proposal); proposal != "" &&
		proposal != IKEProposalModern && proposal != IKEProposalLegacy {
		return false
	}
	if transport := strings.ToLower(strings.TrimSpace(rule.IMS.Transport)); transport != "" &&
		transport != "tcp" && transport != "udp" {
		return false
	}
	if encryption := strings.ToLower(strings.TrimSpace(rule.IMS.IPSecEncryption)); encryption != "" &&
		encryption != "aes-cbc" && encryption != "null" {
		return false
	}
	if mode := strings.ToLower(strings.TrimSpace(rule.IMS.IPSecMode)); mode != "" &&
		mode != "required" && mode != "optional" && mode != "disabled" {
		return false
	}
	if country := strings.ToUpper(strings.TrimSpace(rule.IMS.PANICountry)); country != "" &&
		country != "AUTO" &&
		(len(country) != 2 || country[0] < 'A' || country[0] > 'Z' || country[1] < 'A' || country[1] > 'Z') {
		return false
	}
	if scheme := strings.ToLower(strings.TrimSpace(rule.IMS.DialURIScheme)); scheme != "" && scheme != "tel" && scheme != "sip" {
		return false
	}
	for _, codec := range rule.IMS.VoiceCodecs {
		switch strings.ToUpper(strings.TrimSpace(codec)) {
		case "PCMA", "PCMU", "AMR", "AMR-WB":
		default:
			return false
		}
	}
	if rule.IMS.RegisterOptions.ExpirySeconds != 0 &&
		(rule.IMS.RegisterOptions.ExpirySeconds < 60 || rule.IMS.RegisterOptions.ExpirySeconds > 86400) {
		return false
	}
	if format := strings.ToLower(strings.TrimSpace(rule.IMS.RegisterOptions.ContactFormat)); format != "" &&
		format != IMSContactFormatStandard && format != IMSContactFormatATT && format != IMSContactFormatGSMA {
		return false
	}
	registerOptions := rule.IMS.RegisterOptions
	if source := strings.ToLower(strings.TrimSpace(registerOptions.ContactUserSource)); source != "" &&
		source != IMSContactUserPublicIdentity && source != IMSContactUserStableInstance {
		return false
	}
	instanceFormat := strings.ToLower(strings.TrimSpace(registerOptions.InstanceIDFormat))
	if instanceFormat != "" && instanceFormat != IMSInstanceIDFormatUUID && instanceFormat != IMSInstanceIDFormatGSMAIMEI {
		return false
	}
	fallback := strings.ToLower(strings.TrimSpace(registerOptions.InstanceIDFallback))
	if fallback != "" && fallback != IMSInstanceIDFallbackUUID && fallback != IMSInstanceIDFallbackZeroIMEI {
		return false
	}
	// A synthetic equipment identity is only allowed by an explicit carrier policy.
	if fallback == IMSInstanceIDFallbackZeroIMEI && instanceFormat != IMSInstanceIDFormatGSMAIMEI {
		return false
	}
	for _, value := range rule.IMS.RegisterOptions.ContactExtraTags {
		if strings.ContainsAny(value, "\r\n") {
			return false
		}
	}
	for _, value := range []*string{rule.IMS.RegisterOptions.SupportedHeader, rule.IMS.RegisterOptions.AllowHeader, rule.IMS.RegisterOptions.PAccessNetworkInfo} {
		if value != nil && strings.ContainsAny(*value, "\r\n") {
			return false
		}
	}
	for _, value := range []string{rule.IMS.UserAgent, rule.IMS.RegisterOptions.PVisitedNetworkID, rule.IMS.RegisterOptions.CellularNetworkInfo} {
		if strings.ContainsAny(value, "\r\n") {
			return false
		}
	}
	for _, value := range rule.IMS.RegisterOptions.AcceptContactTags {
		if strings.ContainsAny(value, "\r\n") {
			return false
		}
	}
	return true
}

func emptyCarrierProfileMatch(match carrierProfileMatch) bool {
	return len(match.HomePLMNs)+len(match.IMSIPrefixes)+len(match.ICCIDPrefixes)+
		len(match.SPNs)+len(match.GID1Prefixes)+len(match.GID2Prefixes) == 0
}

func hexString(value string) bool {
	for _, item := range value {
		if item >= '0' && item <= '9' || item >= 'a' && item <= 'f' || item >= 'A' && item <= 'F' {
			continue
		}
		return false
	}
	return value != ""
}

func decimalString(value string) bool {
	if value == "" {
		return false
	}
	for _, item := range value {
		if item < '0' || item > '9' {
			return false
		}
	}
	return true
}

// ResolveCarrierProfile returns the most specific built-in match. Exact SIM
// attributes add specificity, so a constrained MVNO rule wins over its host
// PLMN without weakening the default match for unrelated subscriptions.
func defaultCarrierProfile() CarrierProfile {
	return CarrierProfile{
		ID:                 CarrierProfileStandard,
		MatchSource:        "standard",
		IKEProposal:        IKEProposalModern,
		AdvertiseEAPOnly:   true,
		IMSIdentityProfile: IMSProfileStandard,
		IMSRegisterProfile: IMSProfileStandard,
		IMSIPSecEncryption: "aes-cbc",
		IMSDialURIScheme:   "tel",
		IMSVoiceCodecs:     []string{"PCMA", "PCMU"},
	}
}

// ResolveCarrierProfile returns the most specific built-in match. Exact SIM
// attributes add specificity, so a constrained MVNO rule wins over its host
// PLMN without weakening the default match for unrelated subscriptions.
func ResolveCarrierProfile(identity SIMIdentity) CarrierProfile {
	resolved := defaultCarrierProfile()
	bestScore := -1
	for _, rule := range carrierProfilesSnapshot() {
		score, source, matched := matchCarrierProfileRule(rule, identity)
		if !matched || score < bestScore {
			continue
		}
		bestScore = score
		resolved = applyCarrierProfileRule(defaultCarrierProfile(), rule, source, identity)
	}
	return resolved
}

// matchCarrierProfileRule evaluates each selector set as an alternative. This
// mirrors carrier-bundle and Android carrier-ID semantics: fields inside one
// selector are ANDed, while separate selector records for the same brand are
// ORed (for example, giffgaff can be identified by either GID1 or SPN).
func matchCarrierProfileRule(rule carrierProfileRule, identity SIMIdentity) (int, string, bool) {
	bestScore := -1
	bestSource := ""
	capacity := len(rule.MatchAny)
	if !emptyCarrierProfileMatch(rule.Match) {
		capacity++
	}
	matches := make([]carrierProfileMatch, 0, capacity)
	if !emptyCarrierProfileMatch(rule.Match) {
		matches = append(matches, rule.Match)
	}
	matches = append(matches, rule.MatchAny...)
	for _, match := range matches {
		score, source, matched := matchCarrierProfile(match, identity)
		if matched && score > bestScore {
			bestScore = score
			bestSource = source
		}
	}
	return bestScore, bestSource, bestScore >= 0
}

func matchCarrierProfile(match carrierProfileMatch, identity SIMIdentity) (int, string, bool) {
	score := 0
	sources := make([]string, 0, 6)
	hasHomePLMNMatch := false
	if len(match.HomePLMNs) > 0 {
		wanted := canonicalPLMN(identity.HomeMCC, identity.HomeMNC)
		if wanted != "" && matchesAny(match.HomePLMNs, func(value string) bool {
			return canonicalPLMNValue(value) == wanted
		}) {
			score += 100
			sources = append(sources, "hplmn")
			hasHomePLMNMatch = true
		} else if identity.HomeMCC != "" && identity.HomeMNC != "" {
			return 0, "", false
		}
	}
	if match.RequireHomePLMN && !hasHomePLMNMatch {
		return 0, "", false
	}
	hasSelectorMatch := false
	for _, selector := range []struct {
		name     string
		weight   int
		values   []string
		actual   string
		foldCase bool
	}{
		{name: "imsi", weight: 80, values: match.IMSIPrefixes, actual: identity.IMSI},
		{name: "iccid", weight: 70, values: match.ICCIDPrefixes, actual: identity.ICCID},
		// GID values identify an MVNO/service profile within a host network and
		// therefore outrank the host issuer's broad ICCID prefix. Otherwise a
		// home-PLMN+ICCID AT&T rule hides RedPocket/Cricket/etc. even when the SIM
		// exposes the carrier bundle's exact GID selector.
		{name: "gid1", weight: 90, values: match.GID1Prefixes, actual: identity.GID1, foldCase: true},
		{name: "gid2", weight: 85, values: match.GID2Prefixes, actual: identity.GID2, foldCase: true},
	} {
		if len(selector.values) == 0 {
			continue
		}
		actual := strings.TrimSpace(selector.actual)
		if actual != "" && matchesAny(selector.values, func(prefix string) bool {
			prefix = strings.TrimSpace(prefix)
			if selector.foldCase {
				return strings.HasPrefix(strings.ToLower(actual), strings.ToLower(prefix))
			}
			return strings.HasPrefix(actual, prefix)
		}) {
			score += selector.weight
			sources = append(sources, selector.name)
			hasSelectorMatch = true
		} else if !hasHomePLMNMatch || selector.name == "gid1" || selector.name == "gid2" ||
			(selector.name == "iccid" && match.RequireICCID) {
			return 0, "", false
		}
	}
	if len(match.SPNs) > 0 {
		spn := strings.TrimSpace(identity.SPN)
		if spn != "" && matchesAny(match.SPNs, func(value string) bool {
			return strings.EqualFold(strings.TrimSpace(value), spn)
		}) {
			score += 20
			sources = append(sources, "spn")
			hasSelectorMatch = true
		} else {
			return 0, "", false
		}
	}
	if !hasHomePLMNMatch && !hasSelectorMatch {
		return 0, "", false
	}
	return score, strings.Join(sources, "+"), score > 0
}

func matchesAny(values []string, match func(string) bool) bool {
	for _, value := range values {
		if match(value) {
			return true
		}
	}
	return false
}

func applyCarrierProfileRule(base CarrierProfile, rule carrierProfileRule, source string, identity SIMIdentity) CarrierProfile {
	base.ID = rule.ID
	base.MatchSource = source
	base.SMSZeroSCTSTimezone = strings.TrimSpace(rule.SMS.ZeroSCTSTimezone)
	base.SubscriberIMSIRewrite = SubscriberIMSIRewrite{
		FromPrefix: strings.TrimSpace(rule.Identity.SubscriberIMSIRewrite.FromPrefix),
		ToPrefix:   strings.TrimSpace(rule.Identity.SubscriberIMSIRewrite.ToPrefix),
	}
	base.RouteMCC = strings.TrimSpace(rule.Route.MCC)
	base.RouteMNC = strings.TrimSpace(rule.Route.MNC)
	if base.RouteMCC == "" {
		currentPLMN := canonicalPLMN(identity.HomeMCC, identity.HomeMNC)
		if currentPLMN != "" {
			for _, m := range append([]carrierProfileMatch{rule.Match}, rule.MatchAny...) {
				for _, plmn := range m.HomePLMNs {
					if canonicalPLMNValue(plmn) == currentPLMN {
						base.RouteMCC = strings.TrimSpace(identity.HomeMCC)
						base.RouteMNC = strings.TrimSpace(identity.HomeMNC)
						break
					}
				}
				if base.RouteMCC != "" {
					break
				}
			}
		}
		if base.RouteMCC == "" {
			for _, m := range append([]carrierProfileMatch{rule.Match}, rule.MatchAny...) {
				for _, plmn := range m.HomePLMNs {
					plmn = canonicalPLMNValue(plmn)
					if len(plmn) >= 5 {
						base.RouteMCC = plmn[:3]
						base.RouteMNC = plmn[3:]
						break
					}
				}
				if base.RouteMCC != "" {
					break
				}
			}
		}
	}
	base.EPDG = strings.ToLower(strings.TrimSpace(rule.EPDG.Hostname))
	if value := strings.TrimSpace(rule.IKE.Proposal); value != "" {
		base.IKEProposal = value
	}
	if rule.IKE.AdvertiseEAPOnly != nil {
		base.AdvertiseEAPOnly = *rule.IKE.AdvertiseEAPOnly
	}
	base.AllowInitialSharedKeyMIC = rule.IKE.AllowInitialSharedKeyMIC
	if value := strings.ToLower(strings.TrimSpace(rule.IMS.Transport)); value != "" {
		base.IMSTransport = value
	}
	if value := strings.TrimSpace(rule.IMS.IdentityProfile); value != "" {
		base.IMSIdentityProfile = value
	}
	if value := strings.TrimSpace(rule.IMS.RegisterProfile); value != "" {
		base.IMSRegisterProfile = value
	}
	if value := strings.ToLower(strings.TrimSpace(rule.IMS.IPSecEncryption)); value != "" {
		base.IMSIPSecEncryption = value
	}
	if value := strings.ToLower(strings.TrimSpace(rule.IMS.IPSecMode)); value != "" {
		base.IMSIPSecMode = value
	}
	base.SMSCenter = strings.TrimSpace(rule.IMS.SMSCenter)
	if rule.IMS.PANIEnabled != nil {
		enabled := *rule.IMS.PANIEnabled
		base.PANIEnabled = &enabled
	}
	base.PANICountry = strings.ToUpper(strings.TrimSpace(rule.IMS.PANICountry))
	base.PANINode = strings.TrimSpace(rule.IMS.PANINode)
	if value := strings.TrimSpace(rule.IMS.UserAgent); value != "" {
		base.IMSUserAgent = value
	}
	if value := strings.ToLower(strings.TrimSpace(rule.IMS.DialURIScheme)); value != "" {
		base.IMSDialURIScheme = value
	}
	if rule.IMS.UserEqPhone != nil {
		base.IMSUserEqPhone = *rule.IMS.UserEqPhone
	}
	if len(rule.IMS.VoiceCodecs) > 0 {
		base.IMSVoiceCodecs = normalizeVoiceCodecs(rule.IMS.VoiceCodecs)
	}
	if rule.IMS.AllowSMSWithoutContactConfirmation != nil {
		base.AllowSMSWithoutContactConfirmation = *rule.IMS.AllowSMSWithoutContactConfirmation
	}
	base.IMSRegisterOptions = applyRegisterOptions(base.IMSRegisterOptions, rule.IMS.RegisterOptions)
	if (base.IMSIdentityProfile == "" || base.IMSIdentityProfile == IMSProfileStandard) && isATTEPDG(base.EPDG) {
		base.IMSIdentityProfile = IMSProfileATT
	}
	if (base.IMSRegisterProfile == "" || base.IMSRegisterProfile == IMSProfileStandard) && isATTEPDG(base.EPDG) {
		base.IMSRegisterProfile = IMSProfileATT
	}
	if base.IMSRegisterProfile == IMSProfileATT {
		if base.IMSRegisterOptions.ContactFormat == "" {
			base.IMSRegisterOptions.ContactFormat = IMSContactFormatATT
		}
		if base.IMSRegisterOptions.ExpirySeconds == 0 {
			base.IMSRegisterOptions.ExpirySeconds = 18400
		}
		if len(base.IMSRegisterOptions.ContactExtraTags) == 0 {
			base.IMSRegisterOptions.ContactExtraTags = []string{`+g.3gpp.accesstype="wlan1"`}
		}
		if base.IMSRegisterOptions.SupportedHeader == nil {
			supported := "path,sec-agree,gruu"
			base.IMSRegisterOptions.SupportedHeader = &supported
		}
		if base.IMSRegisterOptions.PVisitedNetworkID == "" {
			base.IMSRegisterOptions.PVisitedNetworkID = "one.att.net"
		}
		base.IMSRegisterOptions.PPreferredIdentity = true
		if len(base.IMSRegisterOptions.AcceptContactTags) == 0 {
			base.IMSRegisterOptions.AcceptContactTags = []string{
				"*;+g.3gpp.smsip",
				`*;+g.3gpp.icsi-ref="urn%3Aurn-7%3A3gpp-service.ims.icsi.mmtel"`,
			}
		}
		if base.PANINode == "" {
			base.PANINode = "000000000000"
		}
	}
	return base
}

func isATTEPDG(epdg string) bool {
	epdg = strings.ToLower(strings.TrimSpace(epdg))
	return epdg == "epdg.epc.att.net" || strings.HasSuffix(epdg, ".att.net")
}

// EffectiveSubscriberIMSI returns the identity presented to EAP-AKA and IMS.
// It never mutates the SIM-reported IMSI stored in runtime state.
func (profile CarrierProfile) EffectiveSubscriberIMSI(imsi string) string {
	imsi = strings.TrimSpace(imsi)
	fromPrefix := strings.TrimSpace(profile.SubscriberIMSIRewrite.FromPrefix)
	toPrefix := strings.TrimSpace(profile.SubscriberIMSIRewrite.ToPrefix)
	if fromPrefix != "" && toPrefix != "" && strings.HasPrefix(imsi, fromPrefix) {
		return toPrefix + strings.TrimPrefix(imsi, fromPrefix)
	}
	return imsi
}

func applyRegisterOptions(base IMSRegisterOptions, rule carrierProfileRegisterOptions) IMSRegisterOptions {
	if value := strings.ToLower(strings.TrimSpace(rule.ContactFormat)); value != "" {
		base.ContactFormat = value
	}
	if value := strings.ToLower(strings.TrimSpace(rule.ContactUserSource)); value != "" {
		base.ContactUserSource = value
	}
	if value := strings.ToLower(strings.TrimSpace(rule.InstanceIDFormat)); value != "" {
		base.InstanceIDFormat = value
	}
	if value := strings.ToLower(strings.TrimSpace(rule.InstanceIDFallback)); value != "" {
		base.InstanceIDFallback = value
	}
	if rule.ExpirySeconds != 0 {
		base.ExpirySeconds = rule.ExpirySeconds
	}
	if len(rule.ContactExtraTags) > 0 {
		base.ContactExtraTags = append([]string(nil), rule.ContactExtraTags...)
	}
	if rule.SupportedHeader != nil {
		value := strings.TrimSpace(*rule.SupportedHeader)
		base.SupportedHeader = &value
	}
	if rule.AllowHeader != nil {
		value := strings.TrimSpace(*rule.AllowHeader)
		base.AllowHeader = &value
	}
	if rule.PPreferredIdentity {
		base.PPreferredIdentity = true
	}
	if value := strings.TrimSpace(rule.PVisitedNetworkID); value != "" {
		base.PVisitedNetworkID = value
	}
	if rule.PAccessNetworkInfo != nil {
		value := strings.TrimSpace(*rule.PAccessNetworkInfo)
		base.PAccessNetworkInfo = &value
	}
	if value := strings.TrimSpace(rule.CellularNetworkInfo); value != "" {
		base.CellularNetworkInfo = value
	}
	if len(rule.AcceptContactTags) > 0 {
		base.AcceptContactTags = append([]string(nil), rule.AcceptContactTags...)
	}
	return base
}

func normalizeVoiceCodecs(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.ToUpper(strings.TrimSpace(value))
		if value == "" {
			continue
		}
		if _, duplicate := seen[value]; duplicate {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func canonicalPLMN(mcc, mnc string) string {
	mcc = strings.TrimSpace(mcc)
	mnc = strings.TrimSpace(mnc)
	if !isNDigits(mcc, 3, 3) || !isNDigits(mnc, 2, 3) {
		return ""
	}
	for len(mnc) < 3 {
		mnc = "0" + mnc
	}
	return mcc + mnc
}

func canonicalPLMNValue(value string) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, "/", ""))
	if len(value) != 5 && len(value) != 6 {
		return ""
	}
	return canonicalPLMN(value[:3], value[3:])
}

// AssignedRoutePLMN remains available to callers that only have the legacy
// identifier pair. New code resolves the complete SIMIdentity so SPN/GID
// selectors can participate.
func AssignedRoutePLMN(iccid, imsi string) (string, string, bool) {
	identity := SIMIdentity{ICCID: strings.TrimSpace(iccid), IMSI: strings.TrimSpace(imsi)}
	if len(identity.IMSI) >= 5 {
		identity.HomeMCC = identity.IMSI[:3]
		for _, length := range []int{3, 2} {
			if len(identity.IMSI) < 3+length {
				continue
			}
			identity.HomeMNC = identity.IMSI[3 : 3+length]
			profile := ResolveCarrierProfile(identity)
			if profile.RouteMCC != "" {
				return profile.RouteMCC, profile.RouteMNC, true
			}
		}
	}
	return "", "", false
}

func IsATT310280(identity SIMIdentity) bool {
	return ResolveCarrierProfile(identity).IMSRegisterProfile == IMSProfileATT
}

func applyAssignedCarrierRoute(identity SIMIdentity) SIMIdentity {
	profile := ResolveCarrierProfile(identity)
	if profile.ID != CarrierProfileStandard && profile.RouteMCC != "" {
		identity.HomeMCC = profile.RouteMCC
		identity.HomeMNC = profile.RouteMNC
		if profile.EPDG != "" {
			identity.EPDG = profile.EPDG
		} else {
			identity.EPDG = standardEPDGHostname(profile.RouteMCC, profile.RouteMNC)
		}
		return identity
	}

	if strings.TrimSpace(identity.ICCID) != "" {
		if mcc, mnc, ok := HomePLMNFromICCID(identity.ICCID); ok {
			imsiCountry := CountryCodeForMCC(identity.HomeMCC)
			iccidCountry := CountryCodeForMCC(mcc)
			if identity.HomeMCC == "" || (imsiCountry != "" && iccidCountry != "" && imsiCountry != iccidCountry) {
				identity.HomeMCC = mcc
				identity.HomeMNC = mnc
			}
		}
	}
	if strings.TrimSpace(identity.EPDG) == "" && identity.HomeMCC != "" && identity.HomeMNC != "" {
		identity.EPDG = standardEPDGHostname(identity.HomeMCC, identity.HomeMNC)
	}
	return identity
}

// CountryCodeForMCC returns the ISO 3166-1 alpha-2 country code associated
// with an MCC known to the carrier compatibility database.
func CountryCodeForMCC(mcc string) string {
	switch strings.TrimSpace(mcc) {
	case "515":
		return "PH"
	case "262":
		return "DE"
	case "204":
		return "NL"
	case "234", "235":
		return "GB"
	case "460":
		return "CN"
	case "454":
		return "HK"
	case "466", "467":
		return "TW"
	case "525":
		return "SG"
	case "440", "441":
		return "JP"
	case "450":
		return "KR"
	case "310", "311", "312", "313", "314", "315", "316":
		return "US"
	case "302":
		return "CA"
	case "505":
		return "AU"
	case "208":
		return "FR"
	case "214":
		return "ES"
	case "222":
		return "IT"
	case "228":
		return "CH"
	case "232":
		return "AT"
	case "206":
		return "BE"
	case "260":
		return "PL"
	case "520":
		return "TH"
	case "510":
		return "ID"
	case "502":
		return "MY"
	}
	return ""
}

// HomePLMNFromICCID infers the home MCC/MNC from well-known global ICCID prefixes.
func HomePLMNFromICCID(iccid string) (mcc, mnc string, ok bool) {
	iccid = strings.TrimSpace(iccid)
	if len(iccid) < 6 || !strings.HasPrefix(iccid, "89") {
		return "", "", false
	}
	prefixes := []struct {
		prefix string
		mcc    string
		mnc    string
	}{
		// Philippines
		{"896366", "515", "66"}, // DITO
		{"896302", "515", "02"}, // Globe
		{"896303", "515", "03"}, // Smart
		// Germany
		{"894920", "262", "02"}, // Vodafone DE
		{"894901", "262", "01"}, // Telekom DE
		{"894902", "262", "03"}, // O2 DE
		{"894903", "262", "03"},
		{"894907", "262", "07"},
		// United Kingdom
		{"894410", "234", "15"}, // Vodafone UK
		{"894415", "234", "15"},
		{"894411", "234", "30"}, // EE
		{"894430", "234", "30"},
		{"894420", "234", "20"}, // Three UK
		{"894421", "234", "10"}, // O2 UK
		// Netherlands
		{"8937204", "204", "04"}, // Vodafone NL
		{"893104", "204", "04"},
		{"893108", "204", "08"}, // KPN
		{"893116", "204", "16"}, // Odido
		// Hong Kong
		{"8985201", "454", "00"}, // CSL
		{"8985203", "454", "03"}, // 3 HK
		{"898523", "454", "03"},
		{"8985204", "454", "12"}, // CMHK
		{"8985206", "454", "06"}, // SmarTone
		// China
		{"898600", "460", "00"}, // China Mobile
		{"898602", "460", "00"},
		{"898604", "460", "00"},
		{"898607", "460", "00"},
		{"898601", "460", "01"}, // China Unicom
		{"898606", "460", "01"},
		{"898609", "460", "01"},
		{"898603", "460", "03"}, // China Telecom
		{"898605", "460", "03"},
		{"898611", "460", "03"},
		// Taiwan
		{"8988601", "466", "92"}, // Chunghwa
		{"8988602", "466", "97"}, // Taiwan Mobile
		{"8988603", "466", "01"}, // FarEasTone
		// Singapore
		{"896501", "525", "01"}, // Singtel
		{"896502", "525", "05"}, // StarHub
		{"896503", "525", "03"}, // M1
		{"896504", "525", "10"}, // SIMBA
	}
	for _, entry := range prefixes {
		if strings.HasPrefix(iccid, entry.prefix) {
			return entry.mcc, entry.mnc, true
		}
	}
	return "", "", false
}

// EPDGDNSClientSubnet returns a deliberately scoped EDNS client subnet for an
// ePDG whose authoritative DNS only exposes addresses to home-country
// resolvers. An empty result means ordinary system DNS remains authoritative.
func EPDGDNSClientSubnet(host string) string {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	for _, rule := range carrierProfilesSnapshot() {
		for _, candidate := range rule.EPDG.DNSHosts {
			if host == strings.ToLower(strings.TrimSuffix(strings.TrimSpace(candidate), ".")) {
				return strings.TrimSpace(rule.EPDG.DNSClientSubnet)
			}
		}
	}
	if idx := strings.Index(host, ".mcc"); idx >= 0 && len(host) >= idx+7 {
		mcc := host[idx+4 : idx+7]
		if decimalString(mcc) {
			if subnet := MCCDefaultClientSubnet(mcc); subnet != "" {
				return subnet
			}
		}
	}
	return ""
}

// MCCDefaultClientSubnet returns the standard GeoDNS EDNS client subnet for a country MCC.
func MCCDefaultClientSubnet(mcc string) string {
	switch strings.TrimSpace(mcc) {
	case "262": // Germany
		return "139.7.0.0/16"
	case "204": // Netherlands
		return "109.39.0.0/16"
	case "234", "235": // UK
		return "212.183.0.0/16"
	case "515": // Philippines
		return "112.198.0.0/16"
	case "454": // Hong Kong
		return "203.0.0.0/16"
	case "466", "467": // Taiwan
		return "210.0.0.0/16"
	case "525": // Singapore
		return "202.166.0.0/16"
	case "440", "441": // Japan
		return "126.0.0.0/16"
	case "450": // South Korea
		return "211.0.0.0/16"
	case "310", "311", "312", "313", "314", "315", "316": // USA
		return "198.228.0.0/16"
	case "302": // Canada
		return "142.0.0.0/16"
	case "505": // Australia
		return "1.120.0.0/16"
	case "520": // Thailand
		return "171.96.0.0/16"
	case "510": // Indonesia
		return "182.0.0.0/16"
	case "502": // Malaysia
		return "115.132.0.0/16"
	case "208": // France
		return "194.51.0.0/16"
	case "214": // Spain
		return "212.166.0.0/16"
	case "222": // Italy
		return "83.224.0.0/16"
	case "228": // Switzerland
		return "178.192.0.0/16"
	case "232": // Austria
		return "194.138.0.0/16"
	case "206": // Belgium
		return "193.190.0.0/16"
	case "260": // Poland
		return "83.0.0.0/16"
	case "268": // Portugal
		return "194.65.0.0/16"
	case "272": // Ireland
		return "193.1.0.0/16"
	case "238": // Denmark
		return "193.162.0.0/16"
	case "240": // Sweden
		return "194.236.0.0/16"
	case "242": // Norway
		return "193.69.0.0/16"
	case "244": // Finland
		return "193.64.0.0/16"
	case "202": // Greece
		return "194.219.0.0/16"
	case "216": // Hungary
		return "195.199.0.0/16"
	case "230": // Czech Republic
		return "195.113.0.0/16"
	case "286": // Turkey
		return "195.175.0.0/16"
	case "425": // Israel
		return "192.114.0.0/16"
	case "404", "405": // India
		return "103.0.0.0/16"
	case "655": // South Africa
		return "196.0.0.0/16"
	case "724": // Brazil
		return "177.0.0.0/16"
	case "334": // Mexico
		return "187.188.0.0/16"
	case "452": // Vietnam
		return "118.69.0.0/16"
	case "455": // Macao
		return "202.175.0.0/16"
	case "530": // New Zealand
		return "202.27.0.0/16"
	case "460": // China
		return "223.5.5.0/24"
	}
	return ""
}

func standardEPDGHostname(mcc, mnc string) string {
	mnc = strings.TrimSpace(mnc)
	for len(mnc) < 3 {
		mnc = "0" + mnc
	}
	return fmt.Sprintf(
		"epdg.epc.mnc%s.mcc%s.pub.3gppnetwork.org",
		mnc,
		strings.TrimSpace(mcc),
	)
}
