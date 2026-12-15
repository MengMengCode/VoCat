package ims

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"vocat/internal/vowifi"
)

const (
	defaultSIPPort              = 5060
	defaultRegistrationExpiry   = 3600 * time.Second
	defaultTransactionTimeout   = 12 * time.Second
	maxAuthenticationChallenges = 3
	defaultPANIWLANNode         = "ffffffffffff"
	registerContactICSIRef      = "urn%3Aurn-7%3A3gpp-service.ims.icsi.mmtel," +
		"urn%3Aurn-7%3A3gpp-service.ims.icsi.sms"
)

var (
	ErrRegistrationRejected      = errors.New("ims: SIP registration was rejected")
	ErrSessionClosed             = errors.New("ims: session is closed")
	ErrRegistrationExpired       = errors.New("ims: registration has expired")
	ErrSMSCapabilityNotConfirmed = errors.New("ims: registrar did not confirm the +g.3gpp.smsip contact")
	errRegisterRequiresTCP       = errors.New("ims: SIP REGISTER requires TCP in MTU compatibility mode")
)

// Config defines only deployment-specific SIP details. If PCSCF or
// LocalAddress is empty, Provider uses the corresponding value proven by the
// TunnelSession. The default transport is TCP and the default port is 5060.
type Config struct {
	PCSCF           string
	LocalAddress    string
	Transport       string
	TransportByPLMN map[string]string
	// AutoTransportFallback tries the alternate transport when there is no SIP
	// response or a UDP REGISTER locally exceeds the compatibility mode budget.
	AutoTransportFallback bool
	Port                  int
	RegistrationExpiry    time.Duration
	TransactionTimeout    time.Duration
	PrivateIdentity       string
	PublicIdentity        string
	UserAgent             string
	SecurityMode          SecurityMode
	IPSecInstaller        IPSecSAInstaller
	ProtectedClientPort   int
	ProtectedServerPort   int
	// SMSCenter is an operator-provided fallback when the SIM leaves EF_SMSP
	// and AT+CSCA empty. It must be an international or national digit string.
	SMSCenter string
	// SMSCenterByPLMN provides narrow carrier fallbacks without applying one
	// operator's service-centre address to every SIM.
	SMSCenterByPLMN map[string]string
	// OnSMS is invoked after a valid inbound RP-DATA/SMS-DELIVER has been
	// decoded. Returning an error causes an RP-ERROR delivery report.
	OnSMS func(context.Context, ReceivedSMS) error
	// OnSMSStatus is invoked for an SMS-STATUS-REPORT received after a
	// submission that requested a delivery report.
	OnSMSStatus func(context.Context, ReceivedSMSStatus) error
	// OnSIMDataDownload receives a decoded SMS-PP download for delivery to the
	// UICC. The callback must return only after the UICC has processed the
	// ENVELOPE command; a nil callback causes an RP-ACK delivery report to
	// acknowledge transport receipt.
	OnSIMDataDownload func(context.Context, SIMDataDownload) error
	// OnUSSD is invoked for a network-originated USSD MESSAGE received over
	// IMS (3GPP TS 24.390). Returning an error is logged but does not affect
	// the 200 OK already sent, because USSI has no RP-ACK transport.
	OnUSSD func(context.Context, ReceivedUSSD) error
	// OnIncomingCall is invoked when an incoming voice call (INVITE) is received over IMS.
	OnIncomingCall func(context.Context, ReceivedCall) error
	// IncomingCallPolicy may handle one new inbound call after ringing starts.
	// A nil policy leaves incoming calls ringing for manual handling.
	IncomingCallPolicy func(context.Context, ReceivedCall) IncomingCallDecision
	// Logger receives structured IMS runtime diagnostics. Inbound SMS logs do
	// not include message text or raw protocol payloads.
	Logger *slog.Logger
}

// ReceivedCall is an incoming voice call event delivered over IMS.
type ReceivedCall struct {
	DeviceID  string
	IMSI      string
	ICCID     string
	CallID    string
	Caller    string
	Called    string
	Timestamp time.Time
}

// Provider implements vowifi.IMSProvider using a small RFC 3261 REGISTER
// transaction and 3GPP AKAv1-MD5 authentication. It has no SIP stack or
// runtime dependency outside the Go standard library.
type Provider struct {
	aka            vowifi.AKAProvider
	config         Config
	installer      IPSecSAInstaller
	transportMu    sync.RWMutex
	transportCache map[string]string
}

func NewProvider(aka vowifi.AKAProvider, config Config) (*Provider, error) {
	if aka == nil {
		return nil, errors.New("ims: AKA provider is required")
	}
	normalized, err := normalizeConfig(config)
	if err != nil {
		return nil, err
	}
	installer := normalized.IPSecInstaller
	if installer == nil {
		installer = defaultIPSecInstaller()
	}
	return &Provider{
		aka: aka, config: normalized, installer: installer,
		transportCache: make(map[string]string),
	}, nil
}

func normalizeConfig(config Config) (Config, error) {
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	if config.Port == 0 {
		config.Port = defaultSIPPort
	}
	if config.Port < 1 || config.Port > 65535 {
		return Config{}, errors.New("ims: SIP port is out of range")
	}
	if config.RegistrationExpiry == 0 {
		config.RegistrationExpiry = defaultRegistrationExpiry
	}
	if config.RegistrationExpiry < time.Minute || config.RegistrationExpiry > 24*time.Hour {
		return Config{}, errors.New("ims: registration expiry must be between one minute and 24 hours")
	}
	if config.TransactionTimeout == 0 {
		config.TransactionTimeout = defaultTransactionTimeout
	}
	if config.TransactionTimeout < time.Second || config.TransactionTimeout > time.Minute {
		return Config{}, errors.New("ims: transaction timeout must be between one second and one minute")
	}
	config.Transport = strings.ToLower(strings.TrimSpace(config.Transport))
	if config.Transport != "" && config.Transport != "udp" && config.Transport != "tcp" {
		return Config{}, fmt.Errorf("ims: unsupported SIP transport %q", config.Transport)
	}
	transportByPLMN := make(map[string]string, len(config.TransportByPLMN))
	for plmn, transport := range config.TransportByPLMN {
		plmn = strings.TrimSpace(plmn)
		transport = strings.ToLower(strings.TrimSpace(transport))
		if !digitsBetween(plmn, 5, 6) {
			return Config{}, fmt.Errorf("ims: invalid transport override PLMN %q", plmn)
		}
		if transport != "udp" && transport != "tcp" {
			return Config{}, fmt.Errorf("ims: unsupported SIP transport %q for PLMN %s", transport, plmn)
		}
		transportByPLMN[plmn] = transport
	}
	config.TransportByPLMN = transportByPLMN
	smsCenterByPLMN := make(map[string]string, len(config.SMSCenterByPLMN))
	for plmn, smsCenter := range config.SMSCenterByPLMN {
		plmn = strings.TrimSpace(plmn)
		smsCenter = strings.TrimSpace(smsCenter)
		if !digitsBetween(plmn, 5, 6) {
			return Config{}, fmt.Errorf("ims: invalid SMS service-centre PLMN %q", plmn)
		}
		if !validSMSCenter(smsCenter) {
			return Config{}, fmt.Errorf("ims: invalid SMS service-centre address for PLMN %s", plmn)
		}
		smsCenterByPLMN[plmn] = smsCenter
	}
	config.SMSCenterByPLMN = smsCenterByPLMN
	if strings.TrimSpace(config.UserAgent) == "" {
		config.UserAgent = "vocat/1"
	}
	if config.SecurityMode == "" {
		config.SecurityMode = SecurityRequired
	}
	switch config.SecurityMode {
	case SecurityRequired, SecurityOptional, SecurityDisabled:
	default:
		return Config{}, fmt.Errorf("ims: unsupported security mode %q", config.SecurityMode)
	}
	if config.ProtectedClientPort != 0 && !validProtectedPort(config.ProtectedClientPort) {
		return Config{}, errors.New("ims: protected client port is invalid")
	}
	if config.ProtectedServerPort != 0 && !validProtectedPort(config.ProtectedServerPort) {
		return Config{}, errors.New("ims: protected server port is invalid")
	}
	if config.ProtectedClientPort != 0 &&
		config.ProtectedClientPort == config.ProtectedServerPort {
		return Config{}, errors.New("ims: protected client and server ports must differ")
	}
	for name, value := range map[string]string{
		"PCSCF": config.PCSCF, "local address": config.LocalAddress,
		"private identity": config.PrivateIdentity, "public identity": config.PublicIdentity,
		"user agent": config.UserAgent,
	} {
		if strings.ContainsAny(value, "\r\n") {
			return Config{}, fmt.Errorf("ims: %s contains a line break", name)
		}
	}
	config.PCSCF = strings.TrimSpace(config.PCSCF)
	config.LocalAddress = strings.TrimSpace(config.LocalAddress)
	config.PrivateIdentity = strings.TrimSpace(config.PrivateIdentity)
	config.PublicIdentity = strings.TrimSpace(config.PublicIdentity)
	config.UserAgent = strings.TrimSpace(config.UserAgent)
	config.SMSCenter = strings.TrimSpace(config.SMSCenter)
	if config.SMSCenter != "" && !validSMSCenter(config.SMSCenter) {
		return Config{}, errors.New("ims: configured SMS service-centre address is invalid")
	}
	return config, nil
}

func validSMSCenter(value string) bool {
	digits := strings.TrimPrefix(strings.TrimSpace(value), "+")
	return digitsBetween(digits, 3, 20)
}

func (provider *Provider) Start(ctx context.Context, request vowifi.IMSRequest) (vowifi.IMSSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if request.Tunnel == nil {
		return nil, errors.New("ims: tunnel session is required")
	}
	tunnel := request.Tunnel.Evidence()
	if !tunnel.Established {
		return nil, vowifi.ErrTunnelNotEstablished
	}
	identities, err := deriveIdentities(request.Identity, provider.config)
	if err != nil {
		return nil, err
	}
	var pcscfCandidates []string
	if provider.config.PCSCF != "" {
		pcscfCandidates = []string{provider.config.PCSCF}
	} else {
		for _, candidate := range tunnel.PCSCF {
			candidate = strings.TrimSpace(candidate)
			if candidate != "" {
				pcscfCandidates = append(pcscfCandidates, candidate)
			}
		}
	}
	if len(pcscfCandidates) == 0 {
		return nil, errors.New("ims: tunnel did not provide a P-CSCF")
	}

	var lastErr error
	for pcscfIndex, pcscf := range pcscfCandidates {
		endpoint, transportHint, err := parsePCSCF(pcscf, provider.config.Port)
		if err != nil {
			lastErr = err
			continue
		}
		if provider.config.PCSCF != "" && !pcscfProvenByTunnel(endpoint, tunnel.PCSCF, provider.config.Port) {
			return nil, errors.New("ims: configured P-CSCF is not proven by the SWu tunnel")
		}
		transport, carrierSelected := carrierTransportForIdentity(provider.config, request.Identity)
		if cached := provider.cachedTransport(request.Identity, tunnel.MTUCompatibility); cached != "" {
			transport = cached
			carrierSelected = true
		}
		if transport == "" && !carrierSelected {
			transport = transportHint
		}
		if transport == "" {
			transport = provider.config.Transport
		}
		if transport == "" {
			transport = "tcp"
		}
		localAddress := provider.config.LocalAddress
		if localAddress == "" {
			if endpointIP := net.ParseIP(endpoint.host); endpointIP != nil && endpointIP.To4() == nil {
				localAddress = tunnel.LocalIPv6
			} else {
				localAddress = tunnel.LocalIPv4
				if strings.TrimSpace(localAddress) == "" {
					localAddress = tunnel.LocalIPv6
				}
			}
		}
		localAddress = strings.TrimSpace(strings.Split(localAddress, "/")[0])
		if localAddress == "" {
			return nil, errors.New("ims: tunnel did not provide a local address")
		}
		if !localAddressProvenByTunnel(localAddress, tunnel) {
			return nil, errors.New("ims: configured local address is not assigned by the SWu tunnel")
		}

		transports := []string{transport}
		if provider.config.AutoTransportFallback {
			alternate := "udp"
			if transport == "udp" {
				alternate = "tcp"
			}
			transports = append(transports, alternate)
		}
		for attempt, candidate := range transports {
			connection, dialErr := dialSIP(ctx, candidate, localAddress, 0, endpoint.address(), tunnel.MTUCompatibility)
			if dialErr != nil {
				lastErr = fmt.Errorf("ims: connect to P-CSCF over %s: %w", candidate, dialErr)
				if attempt+1 < len(transports) && ctx.Err() == nil {
					provider.logTransportFallback(request.Identity, candidate, transports[attempt+1], lastErr)
					continue
				}
				break
			}
			session, sessionErr := newSessionWithContext(ctx, provider, request, identities, endpoint, candidate, connection, tunnel)
			if sessionErr != nil {
				_ = connection.Close()
				lastErr = sessionErr
				break
			}
			establishErr := session.establish(ctx)
			if establishErr == nil {
				provider.rememberTransport(request.Identity, candidate, tunnel.MTUCompatibility)
				if attempt > 0 || pcscfIndex > 0 {
					provider.config.Logger.Info("IMS automatic transport fallback succeeded",
						"carrier_profile", vowifi.ResolveCarrierProfile(request.Identity).ID,
						"transport", candidate)
				}
				return session, nil
			}
			sipResponseObserved := session.evidence.LastSIPCode != 0
			requiresTCP := errors.Is(establishErr, errRegisterRequiresTCP)
			cleanupErr := session.abort()
			lastErr = establishErr
			if requiresTCP && cleanupErr != nil {
				return nil, errors.Join(establishErr, fmt.Errorf("ims: roll back UDP registration: %w", cleanupErr))
			}
			if sipResponseObserved && !requiresTCP {
				return nil, establishErr
			}
			if attempt+1 >= len(transports) || ctx.Err() != nil {
				break
			}
			if requiresTCP {
				provider.config.Logger.Info("IMS SIP REGISTER exceeds the UDP budget; trying TCP", "error", establishErr)
			} else {
				provider.logTransportFallback(request.Identity, candidate, transports[attempt+1], establishErr)
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

func transportForIdentity(config Config, identity vowifi.SIMIdentity) string {
	if transport, selected := carrierTransportForIdentity(config, identity); selected {
		return transport
	}
	return config.Transport
}

func carrierTransportForIdentity(config Config, identity vowifi.SIMIdentity) (string, bool) {
	mcc := strings.TrimSpace(identity.HomeMCC)
	mnc := strings.TrimSpace(identity.HomeMNC)
	if transport := config.TransportByPLMN[mcc+mnc]; transport != "" {
		return transport, true
	}
	if transport := vowifi.ResolveCarrierProfile(identity).IMSTransport; transport != "" {
		return transport, true
	}
	return "", false
}

func transportCacheKey(identity vowifi.SIMIdentity, mtuCompatibility bool) string {
	prefix := ""
	if mtuCompatibility {
		prefix = "mtu:"
	}
	if iccid := strings.TrimSpace(identity.ICCID); iccid != "" {
		return prefix + "iccid:" + iccid
	}
	return prefix + "plmn:" + strings.TrimSpace(identity.HomeMCC) + "/" + strings.TrimSpace(identity.HomeMNC)
}

func (provider *Provider) cachedTransport(identity vowifi.SIMIdentity, mtuCompatibility bool) string {
	provider.transportMu.RLock()
	transport := provider.transportCache[transportCacheKey(identity, mtuCompatibility)]
	provider.transportMu.RUnlock()
	return transport
}

func (provider *Provider) rememberTransport(identity vowifi.SIMIdentity, transport string, mtuCompatibility bool) {
	provider.transportMu.Lock()
	provider.transportCache[transportCacheKey(identity, mtuCompatibility)] = transport
	provider.transportMu.Unlock()
}

func (provider *Provider) logTransportFallback(identity vowifi.SIMIdentity, from, to string, err error) {
	provider.config.Logger.Warn("IMS P-CSCF did not respond; trying alternate SIP transport",
		"carrier_profile", vowifi.ResolveCarrierProfile(identity).ID,
		"from_transport", from, "to_transport", to, "error", err)
}

type identitySet struct {
	domain  string
	private string
	public  string
	user    string
	// Set only when deriveIdentities generates the REGISTER-only identity.
	// The zero value preserves legacy behavior for explicitly supplied identities.
	temporaryPublic bool
}

func deriveIdentities(identity vowifi.SIMIdentity, config Config) (identitySet, error) {
	imsi := strings.TrimSpace(identity.IMSI)
	profile := vowifi.ResolveCarrierProfile(identity)
	imsi = profile.EffectiveSubscriberIMSI(imsi)
	if !digitsBetween(imsi, 5, 16) {
		return identitySet{}, errors.New("ims: SIM IMSI is unavailable or invalid")
	}
	mcc := strings.TrimSpace(profile.RouteMCC)
	mnc := strings.TrimSpace(profile.RouteMNC)
	if mcc == "" || mnc == "" {
		mcc = strings.TrimSpace(identity.HomeMCC)
		mnc = strings.TrimSpace(identity.HomeMNC)
	}
	if !digitsBetween(mcc, 3, 3) || !digitsBetween(mnc, 2, 3) {
		return identitySet{}, errors.New("ims: home PLMN is unavailable or invalid")
	}
	for len(mnc) < 3 {
		mnc = "0" + mnc
	}
	domain := fmt.Sprintf("ims.mnc%s.mcc%s.3gppnetwork.org", mnc, mcc)
	privateDomain := domain
	publicDomain := domain
	if profile.IMSIdentityProfile == vowifi.IMSProfileATT {
		// AT&T provisions the IMPI and IMPU in its ISIM domains rather than
		// the generic 3GPP PLMN IMS domain.
		domain = "one.att.net"
		privateDomain = "private.att.net"
		publicDomain = "one.att.net"
	}
	privateIdentity := config.PrivateIdentity
	if privateIdentity == "" {
		privateIdentity = imsi + "@" + privateDomain
	}
	publicIdentity := config.PublicIdentity
	if publicIdentity == "" {
		publicIdentity = "sip:" + imsi + "@" + publicDomain
	}
	if strings.ContainsAny(privateIdentity+publicIdentity, "\r\n") ||
		!strings.Contains(privateIdentity, "@") ||
		(!strings.HasPrefix(strings.ToLower(publicIdentity), "sip:") &&
			!strings.HasPrefix(strings.ToLower(publicIdentity), "sips:")) {
		return identitySet{}, errors.New("ims: configured IMS identity is invalid")
	}
	user := strings.TrimPrefix(strings.TrimPrefix(publicIdentity, "sip:"), "sips:")
	if at := strings.IndexByte(user, '@'); at >= 0 {
		user = user[:at]
	}
	if user == "" || strings.ContainsAny(user, "<>\" \t;") {
		return identitySet{}, errors.New("ims: public identity user is invalid")
	}
	return identitySet{domain: domain, private: privateIdentity, public: publicIdentity, user: user, temporaryPublic: config.PublicIdentity == ""}, nil
}

type pcscfEndpoint struct {
	host string
	port int
}

func (endpoint pcscfEndpoint) address() string {
	return net.JoinHostPort(endpoint.host, strconv.Itoa(endpoint.port))
}

func parsePCSCF(raw string, defaultPort int) (pcscfEndpoint, string, error) {
	value := strings.Trim(strings.TrimSpace(raw), "<>")
	lower := strings.ToLower(value)
	if strings.HasPrefix(lower, "sip:") {
		value = value[4:]
	} else if strings.HasPrefix(lower, "sips:") {
		value = value[5:]
	}
	transport := ""
	if separator := strings.IndexAny(value, ";?"); separator >= 0 {
		parameters := value[separator+1:]
		value = value[:separator]
		for _, parameter := range strings.FieldsFunc(parameters, func(character rune) bool {
			return character == ';' || character == '&'
		}) {
			key, parameterValue, found := strings.Cut(parameter, "=")
			if found && strings.EqualFold(strings.TrimSpace(key), "transport") {
				transport = strings.ToLower(strings.TrimSpace(parameterValue))
			}
		}
	}
	if at := strings.LastIndexByte(value, '@'); at >= 0 {
		value = value[at+1:]
	}
	value = strings.TrimSpace(value)
	if value == "" || strings.ContainsAny(value, "\r\n/") {
		return pcscfEndpoint{}, "", errors.New("ims: invalid P-CSCF address")
	}

	host := value
	port := defaultPort
	if parsedHost, parsedPort, err := net.SplitHostPort(value); err == nil {
		host = parsedHost
		numericPort, parseErr := strconv.Atoi(parsedPort)
		if parseErr != nil || numericPort < 1 || numericPort > 65535 {
			return pcscfEndpoint{}, "", errors.New("ims: invalid P-CSCF port")
		}
		port = numericPort
	} else if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		host = strings.Trim(value, "[]")
	} else if strings.Count(value, ":") == 1 {
		candidateHost, candidatePort, found := strings.Cut(value, ":")
		if found {
			numericPort, parseErr := strconv.Atoi(candidatePort)
			if parseErr != nil || numericPort < 1 || numericPort > 65535 {
				return pcscfEndpoint{}, "", errors.New("ims: invalid P-CSCF port")
			}
			host = candidateHost
			port = numericPort
		}
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" || strings.ContainsAny(host, " \t<>\"") {
		return pcscfEndpoint{}, "", errors.New("ims: invalid P-CSCF host")
	}
	if transport != "" && transport != "udp" && transport != "tcp" {
		return pcscfEndpoint{}, "", fmt.Errorf("ims: unsupported P-CSCF transport %q", transport)
	}
	return pcscfEndpoint{host: host, port: port}, transport, nil
}

func pcscfProvenByTunnel(endpoint pcscfEndpoint, candidates []string, defaultPort int) bool {
	for _, candidate := range candidates {
		proven, _, err := parsePCSCF(candidate, defaultPort)
		if err != nil {
			continue
		}
		if proven.port == endpoint.port && equalHost(proven.host, endpoint.host) {
			return true
		}
	}
	return false
}

func equalHost(left string, right string) bool {
	leftIP := net.ParseIP(strings.Trim(left, "[]"))
	rightIP := net.ParseIP(strings.Trim(right, "[]"))
	if leftIP != nil || rightIP != nil {
		return leftIP != nil && rightIP != nil && leftIP.Equal(rightIP)
	}
	return strings.EqualFold(strings.TrimSpace(left), strings.TrimSpace(right))
}

func localAddressProvenByTunnel(localAddress string, tunnel vowifi.TunnelEvidence) bool {
	localIP := net.ParseIP(strings.Trim(localAddress, "[]"))
	if localIP == nil {
		return false
	}
	for _, candidate := range []string{tunnel.LocalIPv4, tunnel.LocalIPv6} {
		candidate = strings.TrimSpace(strings.Split(candidate, "/")[0])
		candidateIP := net.ParseIP(strings.Trim(candidate, "[]"))
		if candidateIP != nil && localIP.Equal(candidateIP) {
			return true
		}
	}
	return false
}

func dialSIP(
	ctx context.Context,
	transport string,
	localAddress string,
	localPort int,
	remoteAddress string,
	mtuCompatibility bool,
) (net.Conn, error) {
	var local net.Addr
	var err error
	switch transport {
	case "udp":
		local, err = net.ResolveUDPAddr("udp", net.JoinHostPort(localAddress, strconv.Itoa(localPort)))
	case "tcp":
		local, err = net.ResolveTCPAddr("tcp", net.JoinHostPort(localAddress, strconv.Itoa(localPort)))
	default:
		return nil, fmt.Errorf("ims: unsupported SIP transport %q", transport)
	}
	if err != nil {
		return nil, fmt.Errorf("resolve tunnel local address: %w", err)
	}
	dialer := net.Dialer{LocalAddr: local}
	if mtuCompatibility && transport == "tcp" {
		configureProtectedTCPDialer(&dialer)
	}
	return dialer.DialContext(ctx, transport, remoteAddress)
}

func listenProtectedTCP(
	ctx context.Context,
	localIP net.IP,
	port int,
	mtuCompatibility bool,
) (*net.TCPListener, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	listenConfig := net.ListenConfig{}
	if mtuCompatibility {
		configureProtectedTCPListener(&listenConfig)
	}
	address := net.JoinHostPort(localIP.String(), strconv.Itoa(port))
	rawListener, err := listenConfig.Listen(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	tcpListener, ok := rawListener.(*net.TCPListener)
	if !ok {
		_ = rawListener.Close()
		return nil, errors.New("ims: protected TCP listener is not a TCP listener")
	}
	return tcpListener, nil
}

type authenticationState struct {
	challenge digestChallenge
	response  []byte
	auts      string
	cnonce    string
	nc        uint32
}

type Session struct {
	provider          *Provider
	request           vowifi.IMSRequest
	identity          identitySet
	endpoint          pcscfEndpoint
	transport         string
	conn              net.Conn
	reader            *bufio.Reader
	initialEndpoint   pcscfEndpoint
	securityMode      SecurityMode
	securityDeclined  bool
	mtuCompatibility  bool
	udpRegisterBudget int

	callID             string
	fromTag            string
	instanceID         string
	pani               string
	paniResolved       bool
	cseq               uint32
	auth               *authenticationState
	securityProposal   securityProposal
	securityAgreement  securityAgreement
	securityActive     bool
	ipsecHandle        IPSecSAHandle
	protectedTCP       *net.TCPListener
	protectedUDP       *net.UDPConn
	failures           chan error
	failureOnce        sync.Once
	writeMu            sync.Mutex
	transactionsMu     sync.Mutex
	transactions       map[sipTransactionKey]chan *sipResponse
	runtimeStarted     bool
	receiveDone        sync.WaitGroup
	inboundMu          sync.Mutex
	inboundConnections map[net.Conn]struct{}
	smsMu              sync.Mutex
	nextRPReference    byte
	callMu             sync.Mutex
	calls              map[string]*imsCall
	ussiMu             sync.Mutex
	ussiDialogs        map[string]*ussiDialog

	// REGISTER presentation is independent from the legacy dialog instance.
	instanceUUID           string
	registerContactOptions *vowifi.IMSRegisterOptions

	mu                  sync.Mutex
	closed              bool
	evidence            vowifi.IMSEvidence
	smsContactConfirmed bool
	expiresAt           time.Time
	refreshContext      context.Context
	refreshCancel       context.CancelFunc
	refreshDone         chan struct{}
}

func (session *Session) configuredSecurityMode() SecurityMode {
	if session != nil && session.securityMode != "" {
		return session.securityMode
	}
	if session != nil && session.provider != nil {
		return session.provider.config.SecurityMode
	}
	return SecurityRequired
}

func newSession(
	provider *Provider,
	request vowifi.IMSRequest,
	identity identitySet,
	endpoint pcscfEndpoint,
	transport string,
	connection net.Conn,
) (*Session, error) {
	return newSessionWithContext(context.Background(), provider, request, identity, endpoint, transport, connection, vowifi.TunnelEvidence{})
}

func newSessionWithContext(
	ctx context.Context,
	provider *Provider,
	request vowifi.IMSRequest,
	identity identitySet,
	endpoint pcscfEndpoint,
	transport string,
	connection net.Conn,
	tunnel vowifi.TunnelEvidence,
) (*Session, error) {
	callToken, err := randomHex(18)
	if err != nil {
		return nil, err
	}
	fromTag, err := randomHex(8)
	if err != nil {
		return nil, err
	}
	instanceID, err := stableInstanceUUID(request)
	if err != nil {
		return nil, err
	}
	instanceURI := "urn:uuid:" + instanceID
	profile := vowifi.ResolveCarrierProfile(request.Identity)
	securityMode := provider.config.SecurityMode
	if profile.IMSIPSecMode != "" {
		securityMode = SecurityMode(profile.IMSIPSecMode)
	}
	if profile.IMSRegisterOptions.ContactFormat == vowifi.IMSContactFormatGSMA {
		instanceURI = sipInstanceID(request.Identity, instanceID)
	}
	refreshContext, refreshCancel := context.WithCancel(context.Background())
	session := &Session{
		provider:           provider,
		securityMode:       securityMode,
		request:            request,
		identity:           identity,
		endpoint:           endpoint,
		initialEndpoint:    endpoint,
		transport:          transport,
		mtuCompatibility:   tunnel.MTUCompatibility,
		conn:               connection,
		callID:             callToken + "@" + addressHost(connection.LocalAddr()),
		fromTag:            fromTag,
		instanceID:         instanceURI,
		instanceUUID:       instanceID,
		pani:               resolveSessionPAccessNetworkInfo(request.Identity, provider.config.Logger),
		paniResolved:       true,
		cseq:               1,
		refreshContext:     refreshContext,
		refreshCancel:      refreshCancel,
		refreshDone:        make(chan struct{}),
		failures:           make(chan error, 1),
		transactions:       make(map[sipTransactionKey]chan *sipResponse),
		inboundConnections: make(map[net.Conn]struct{}),
		calls:              make(map[string]*imsCall),
		ussiDialogs:        make(map[string]*ussiDialog),
		evidence: vowifi.IMSEvidence{
			RegistrationState: "registering",
			Transport:         transport,
		},
	}
	if profile.IMSRegisterOptions.ContactUserSource != "" || profile.IMSRegisterOptions.InstanceIDFormat != "" || profile.IMSRegisterOptions.InstanceIDFallback != "" {
		// Keep an explicit Contact policy stable across registration refreshes
		// and deregistration, even if installed carrier profiles are reloaded.
		options := profile.IMSRegisterOptions
		options.ContactExtraTags = append([]string(nil), options.ContactExtraTags...)
		session.registerContactOptions = &options
	}
	if transport == "tcp" {
		session.reader = bufio.NewReader(connection)
	} else if tunnel.MTUCompatibility {
		session.udpRegisterBudget = udpRegisterBudget(tunnel.DataplaneMode, addressIP(connection.LocalAddr()))
	}
	if securityMode != SecurityDisabled {
		localIP := addressIP(connection.LocalAddr())
		if localIP == nil {
			refreshCancel()
			return nil, errors.New("ims: protected local IP address is unavailable")
		}
		protectedClientPort := provider.config.ProtectedClientPort
		protectedServerPort := provider.config.ProtectedServerPort
		if vowifi.IsATT310280(request.Identity) && protectedServerPort == 0 {
			protectedServerPort = 6000
		}
		if securityEncryptionForIdentity(request.Identity) == "null" {
			if protectedClientPort == 0 {
				protectedClientPort = 5062
			}
			if protectedServerPort == 0 {
				protectedServerPort = 5063
			}
		}
		proposal, err := newSecurityProposal(
			localIP,
			protectedClientPort,
			protectedServerPort,
		)
		if err != nil {
			refreshCancel()
			return nil, err
		}
		proposal.encryption = securityEncryptionForIdentity(request.Identity)
		if vowifi.IsATT310280(request.Identity) {
			proposal.integrityAlgorithms = []string{"hmac-sha-1-96"}
			proposal.encryptionAlgorithmsList = []string{"aes-cbc"}
		}
		session.securityProposal = proposal
		// Incoming INVITEs with SDP can span several TCP segments. A userspace
		// tunnel's virtual MTU does not account for both encapsulation layers.
		// Advertise the smaller MSS on the inbound SIP listener only. Leave the
		// selected REGISTER transport and the global MTU preference unchanged.
		limitInbound := session.mtuCompatibility || (tunnel.DataplaneMode == "userspace" && provider.config.IncomingCallPolicy != nil)
		protectedTCP, err := listenProtectedTCP(
			ctx,
			append(net.IP(nil), localIP...),
			proposal.portServer,
			limitInbound,
		)
		if err != nil && limitInbound && !session.mtuCompatibility && ctx.Err() == nil {
			// Preserve ordinary registration on platforms that cannot set MSS.
			protectedTCP, err = listenProtectedTCP(ctx, localIP, proposal.portServer, false)
		}
		if err != nil {
			refreshCancel()
			return nil, fmt.Errorf("ims: reserve protected TCP server port: %w", err)
		}
		protectedUDP, err := net.ListenUDP(
			"udp",
			&net.UDPAddr{IP: append(net.IP(nil), localIP...), Port: proposal.portServer},
		)
		if err != nil {
			_ = protectedTCP.Close()
			refreshCancel()
			return nil, fmt.Errorf("ims: reserve protected UDP server port: %w", err)
		}
		session.protectedTCP = protectedTCP
		session.protectedUDP = protectedUDP
	}
	return session, nil
}

func securityEncryptionForIdentity(identity vowifi.SIMIdentity) string {
	return vowifi.ResolveCarrierProfile(identity).IMSIPSecEncryption
}

func (session *Session) abort() error {
	session.refreshCancel()
	_ = session.conn.Close()
	if session.protectedTCP != nil {
		_ = session.protectedTCP.Close()
	}
	if session.protectedUDP != nil {
		_ = session.protectedUDP.Close()
	}
	session.clearAuthentication()
	if session.ipsecHandle != nil {
		return session.ipsecHandle.Close(context.Background())
	}
	return nil
}

func (session *Session) establish(ctx context.Context) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	response, err := session.register(ctx, int(session.provider.config.RegistrationExpiry/time.Second))
	if err != nil {
		session.evidence.RegistrationState = "failed"
		return err
	}
	if response.StatusCode != 200 {
		session.evidence.RegistrationState = "rejected"
		phase := "initial"
		if session.auth != nil {
			phase = "authenticated"
		}
		return registrationRejectionError(response, phase)
	}
	if err := session.applyRegistrationEvidence(response); err != nil {
		return err
	}
	if err := session.startRuntimeReceivers(); err != nil {
		return err
	}
	go session.refreshLoop()
	return nil
}

// registrationRejectionError preserves the registrar's safe diagnostic text.
// Operators commonly use the SIP reason phrase, Reason, or Warning header to
// distinguish an unprovisioned subscriber from a malformed REGISTER. Do not
// include authentication headers here because they contain AKA material.
func registrationRejectionError(response *sipResponse, phase string) error {
	if response == nil {
		return fmt.Errorf("%w: empty SIP response", ErrRegistrationRejected)
	}
	phase = strings.TrimSpace(phase)
	if phase == "" {
		phase = "unknown"
	}
	message := fmt.Sprintf(
		"%s: SIP %d",
		phase+" REGISTER was rejected",
		response.StatusCode,
	)
	if reason := safeSIPDiagnostic(response.Reason); reason != "" {
		message += " " + reason
	}
	for _, header := range []string{"Reason", "Warning"} {
		for _, value := range response.values(header) {
			if value = safeSIPDiagnostic(value); value != "" {
				message += fmt.Sprintf("; %s: %s", header, value)
			}
		}
	}
	// P-Debug-Info is carrier-generated but can contain subscriber identifiers.
	// Surface only a fixed classification for the O2 security-agreement error;
	// never copy the raw header into logs or API responses.
	for _, value := range response.values("P-Debug-Info") {
		if strings.Contains(strings.ToLower(value), "no matched security item") {
			message += "; carrier detail: no matched IMS security item"
			break
		}
	}
	return fmt.Errorf("%w: %s", ErrRegistrationRejected, message)
}

func safeSIPDiagnostic(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	const maximum = 256
	if len(value) > maximum {
		value = value[:maximum] + "..."
	}
	return value
}

const maxRegistrationIntervalRetries = 2

// register completes a REGISTER transaction, including AKA challenges, and
// advances cached qop=auth credentials when the registrar permits preauthentication.
func (session *Session) register(ctx context.Context, expires int) (*sipResponse, error) {
	profile := vowifi.ResolveCarrierProfile(session.request.Identity)
	if profile.IMSRegisterOptions.ExpirySeconds != 0 && expires > 0 {
		expires = profile.IMSRegisterOptions.ExpirySeconds
	}
	intervalRetries := 0
	for challenges := 0; challenges <= maxAuthenticationChallenges; challenges++ {
		cseq := session.cseq
		session.cseq++
		authorization := ""
		authorizationHeader := ""
		if session.auth != nil {
			session.auth.nc++
			credentials := digestCredentials{
				Username:    session.identity.private,
				AKAResponse: session.auth.response,
				AUTS:        session.auth.auts,
				URI:         "sip:" + session.identity.domain,
				Method:      "REGISTER",
				CNonce:      session.auth.cnonce,
				NC:          session.auth.nc,
			}
			authorization = buildDigestAuthorization(session.auth.challenge, credentials)
			if session.auth.challenge.Proxy {
				authorizationHeader = "Proxy-Authorization"
			} else {
				authorizationHeader = "Authorization"
			}
		}
		request, err := session.buildRegister(cseq, expires, authorizationHeader, authorization)
		if err != nil {
			return nil, err
		}
		if !session.runtimeStarted && session.udpRegisterBudget > 0 {
			budget := session.udpRegisterBudget
			if session.securityActive {
				budget -= imsESPOverhead(session.securityAgreement.selected.encryption)
			}
			if len(request) >= budget {
				return nil, fmt.Errorf("%w: %d-byte request, UDP budget %d bytes", errRegisterRequiresTCP, len(request), budget)
			}
		}
		response, err := session.exchange(ctx, request, cseq)
		if err != nil {
			return nil, err
		}
		session.evidence.LastSIPCode = response.StatusCode
		if response.StatusCode == 423 && expires > 0 {
			minExpires, err := minExpiresFromResponse(response)
			if err != nil {
				return nil, err
			}
			if minExpires <= expires {
				return nil, fmt.Errorf("ims: SIP 423 Min-Expires %d does not exceed requested Expires %d", minExpires, expires)
			}
			if intervalRetries >= maxRegistrationIntervalRetries {
				return nil, errors.New("ims: too many SIP registration interval retries")
			}
			expires = minExpires
			intervalRetries++
			challenges--
			continue
		}
		if response.StatusCode != 401 && response.StatusCode != 407 {
			return response, nil
		}
		if challenges == maxAuthenticationChallenges {
			break
		}
		if session.securityActive {
			return nil, errors.New("ims: protected registration was challenged again")
		}
		challenge, err := challengeFromResponse(response)
		if err != nil {
			return nil, err
		}
		agreement, useSecurity, err := session.securityFromResponse(response)
		if err != nil {
			return nil, err
		}
		preference := ""
		if vowifi.IsATT310280(session.request.Identity) {
			preference = "isim_strict"
		}
		material, err := authenticateAKA(ctx, session.provider.aka, session.request.Identity, challenge, preference)
		if err != nil {
			return nil, err
		}
		if len(material.auts) == 0 && useSecurity {
			if err := session.activateIPSec(ctx, agreement, material.ck, material.ik); err != nil {
				clearAKAMaterial(&material)
				return nil, err
			}
		}
		credentials, err := newDigestCredentials(
			session.identity.private,
			material.response,
			"sip:"+session.identity.domain,
			"REGISTER",
			1,
		)
		if err != nil {
			clearAKAMaterial(&material)
			return nil, err
		}
		auts := base64.StdEncoding.EncodeToString(material.auts)
		session.clearAuthentication()
		session.auth = &authenticationState{
			challenge: challenge,
			response:  append([]byte(nil), material.response...),
			auts:      auts,
			cnonce:    credentials.CNonce,
		}
		clearAKAMaterial(&material)
	}
	return nil, errors.New("ims: too many SIP authentication challenges")
}

func challengeFromResponse(response *sipResponse) (digestChallenge, error) {
	header := "WWW-Authenticate"
	proxy := false
	if response.StatusCode == 407 {
		header = "Proxy-Authenticate"
		proxy = true
	}
	var lastError error
	for _, value := range response.values(header) {
		challenge, err := parseDigestChallenge(value, proxy)
		if err == nil {
			return challenge, nil
		}
		lastError = err
	}
	if lastError == nil {
		lastError = errors.New("ims: authentication response omitted a digest challenge")
	}
	return digestChallenge{}, lastError
}

func minExpiresFromResponse(response *sipResponse) (int, error) {
	if response == nil {
		return 0, errors.New("ims: missing SIP response")
	}
	for _, value := range response.values("Min-Expires") {
		for _, part := range splitHeaderValues([]string{value}) {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			seconds, err := strconv.Atoi(part)
			if err == nil && seconds > 0 {
				return seconds, nil
			}
		}
	}
	return 0, errors.New("ims: missing or invalid Min-Expires header in SIP 423 response")
}

func (session *Session) buildRegister(
	cseq uint32,
	expires int,
	authorizationHeader string,
	authorization string,
) ([]byte, error) {
	profile := vowifi.ResolveCarrierProfile(session.request.Identity)
	registerOptions := profile.IMSRegisterOptions
	branch, err := randomHex(12)
	if err != nil {
		return nil, err
	}
	local := session.conn.LocalAddr().String()
	contactAddress := session.contactAddress()
	transportUpper := strings.ToUpper(session.transport)
	requestURI := "sip:" + session.identity.domain
	routeURI := "sip:" + session.endpoint.address() + ";transport=" + session.transport + ";lr"
	contact := session.buildContact(contactAddress, session.contactOptions(registerOptions))

	defaultSupported := "path, gruu"
	defaultAllow := imsAllowedMethods
	supported := defaultSupported
	if registerOptions.SupportedHeader != nil {
		supported = *registerOptions.SupportedHeader
	}
	allow := defaultAllow
	if registerOptions.AllowHeader != nil {
		allow = *registerOptions.AllowHeader
	}

	userAgent := session.imsUserAgent()

	lines := []string{
		"REGISTER " + requestURI + " SIP/2.0",
		fmt.Sprintf("Via: SIP/2.0/%s %s;branch=z9hG4bK%s;rport", transportUpper, local, branch),
		"Max-Forwards: 70",
		"Route: <" + routeURI + ">",
		"From: <" + session.identity.public + ">;tag=" + session.fromTag,
		"To: <" + session.identity.public + ">",
		"Call-ID: " + session.callID,
		fmt.Sprintf("CSeq: %d REGISTER", cseq),
		"Contact: " + contact,
		fmt.Sprintf("Expires: %d", expires),
	}
	if supported != "" {
		lines = append(lines, "Supported: "+supported)
	}
	if allow != "" {
		lines = append(lines, "Allow: "+allow)
	}
	lines = append(lines, "User-Agent: "+userAgent)

	if registerOptions.PPreferredIdentity {
		lines = append(lines, "P-Preferred-Identity: <"+session.identity.public+">")
	}
	if value := strings.TrimSpace(registerOptions.PVisitedNetworkID); value != "" {
		lines = append(lines, `P-Visited-Network-ID: "`+value+`"`)
	}
	// PANI describes this UE's access and is stable for the complete IMS
	// session. The same UE-provided value is used by REGISTER, MESSAGE,
	// RP-ACK and dialog requests; it never claims to be network-provided.
	if pani := session.pAccessNetworkInfo(); pani != "" {
		lines = append(lines, "P-Access-Network-Info: "+pani)
	}
	cellularInfo := strings.TrimSpace(registerOptions.CellularNetworkInfo)
	if cellularInfo == "" && vowifi.IsATT310280(session.request.Identity) {
		mcc := strings.TrimSpace(session.request.Identity.HomeMCC)
		mnc := strings.TrimSpace(session.request.Identity.HomeMNC)
		if len(mnc) == 2 {
			mnc = "0" + mnc
		}
		if mcc != "" && mnc != "" {
			cellularInfo = fmt.Sprintf("3GPP-E-UTRAN-FDD;utran-cell-id-3gpp=%s%s0000000;cell-info-age=0", mcc, mnc)
		}
	}
	if cellularInfo != "" {
		lines = append(lines, "Cellular-Network-Info: "+cellularInfo)
	}

	acceptContactTags := []string{
		"*;+g.3gpp.smsip",
		`*;+g.3gpp.icsi-ref="urn%3Aurn-7%3A3gpp-service.ims.icsi.mmtel"`,
	}
	if registerOptions.AcceptContactTags != nil {
		acceptContactTags = registerOptions.AcceptContactTags
	}
	for _, tag := range acceptContactTags {
		lines = append(lines, "Accept-Contact: "+tag)
	}

	if session.securityOffered() {
		lines = append(lines,
			"Security-Client: "+session.securityClientValue(),
			"Require: sec-agree",
			"Proxy-Require: sec-agree",
		)
		if session.securityActive {
			lines = append(lines, "Security-Verify: "+session.securityAgreement.verifyValue)
		}
	}
	if authorization != "" {
		if session.securityOffered() {
			integrity := "no"
			if session.securityActive {
				integrity = "yes"
			}
			authorization += ", integrity-protected=" + integrity
		}
		lines = append(lines, authorizationHeader+": "+authorization)
	} else if session.shouldSendEmptyDigestAuthorization() {
		identityAuthorization := session.emptyDigestAuthorization()
		if session.securityActive {
			identityAuthorization = strings.Replace(identityAuthorization, "integrity-protected=no", "integrity-protected=yes", 1)
		}
		lines = append(lines, "Authorization: "+identityAuthorization)
	}
	lines = append(lines, "Content-Length: 0", "", "")
	return []byte(strings.Join(lines, "\r\n")), nil
}

// buildContact constructs the REGISTER Contact value for the selected carrier format.
func (session *Session) buildContact(contactAddress string, registerOptions vowifi.IMSRegisterOptions) string {
	base := "<" + session.registerContactURI(contactAddress, registerOptions) + ">"
	instanceID := session.registerInstanceID(registerOptions)
	icsiRef := registerContactICSIRef

	switch registerOptions.ContactFormat {
	case vowifi.IMSContactFormatATT:
		extra := ""
		for _, tag := range registerOptions.ContactExtraTags {
			extra += ";" + tag
		}
		return fmt.Sprintf(
			`%s%s;audio;+g.3gpp.smsip;+g.3gpp.icsi-ref="%s";+sip.instance="<%s>"`,
			base, extra, icsiRef, instanceID,
		)
	case vowifi.IMSContactFormatGSMA:
		extra := ""
		for _, tag := range registerOptions.ContactExtraTags {
			extra += ";" + tag
		}
		return fmt.Sprintf(
			`%s;+g.3gpp.icsi-ref="%s"%s;+sip.instance="<%s>"`,
			base, icsiRef, extra, instanceID,
		)
	default:
		extra := ""
		for _, tag := range registerOptions.ContactExtraTags {
			extra += ";" + tag
		}
		return fmt.Sprintf(
			`%s;+sip.instance="<%s>";+g.3gpp.smsip;audio;+g.3gpp.icsi-ref="%s"%s`,
			base, instanceID, icsiRef, extra,
		)
	}
}

// sipInstanceID uses the standardized GSMA device-instance URI when a valid
// modem identity is available and keeps the generated UUID as the fallback.
func sipInstanceID(identity vowifi.SIMIdentity, fallback string) string {
	imei := strings.TrimSpace(identity.IMEI)
	if len(imei) == 15 {
		valid := true
		for _, digit := range imei {
			if digit < '0' || digit > '9' {
				valid = false
				break
			}
		}
		if valid {
			return "urn:gsma:imei:" + imei + "-0"
		}
	}
	return "urn:uuid:" + strings.TrimSpace(fallback)
}

func (session *Session) imsRegisterOptions() vowifi.IMSRegisterOptions {
	if session == nil {
		return vowifi.IMSRegisterOptions{}
	}
	return vowifi.ResolveCarrierProfile(session.request.Identity).IMSRegisterOptions
}

func (session *Session) imsUserAgent() string {
	if session != nil && session.provider != nil {
		if value := strings.TrimSpace(session.provider.config.UserAgent); value != "" {
			if value != "vocat/1" {
				return value
			}
		}
	}
	if session != nil {
		profile := vowifi.ResolveCarrierProfile(session.request.Identity)
		if value := strings.TrimSpace(profile.IMSUserAgent); value != "" {
			return value
		}
		if vowifi.IsATT310280(session.request.Identity) {
			return "SimAdmin VoWiFi"
		}
	}
	if session != nil && session.provider != nil {
		if value := strings.TrimSpace(session.provider.config.UserAgent); value != "" {
			return value
		}
	}
	return "vocat/1"
}

func (session *Session) imsLogger() *slog.Logger {
	if session != nil && session.provider != nil && session.provider.config.Logger != nil {
		return session.provider.config.Logger
	}
	return slog.Default()
}

// resolveSessionPAccessNetworkInfo freezes the selected value when the IMS
// session is created. This prevents a carrier-profile reload from changing
// access identity between REGISTER, SMS MESSAGE and its RP-ACK.
func resolveSessionPAccessNetworkInfo(identity vowifi.SIMIdentity, logger *slog.Logger) string {
	if logger == nil {
		logger = slog.Default()
	}
	profile := vowifi.ResolveCarrierProfile(identity)
	if profile.PANIEnabled != nil && !*profile.PANIEnabled {
		return ""
	}
	if configured := profile.IMSRegisterOptions.PAccessNetworkInfo; configured != nil {
		return appendPaniCountry(ueProvidedPANI(*configured), identity, profile, logger)
	}

	node := strings.ToLower(strings.TrimSpace(profile.PANINode))
	if decoded, err := hex.DecodeString(node); err != nil || len(decoded) != 6 {
		node = defaultPANIWLANNode
	}
	if node == "" {
		return ""
	}
	value := "IEEE-802.11;i-wlan-node-id=" + node
	return appendPaniCountry(value, identity, profile, logger)
}

func appendPaniCountry(value string, identity vowifi.SIMIdentity, profile vowifi.CarrierProfile, logger *slog.Logger) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return value
	}
	parts := strings.Split(value, ";")
	for _, parameter := range parts {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(parameter)), "country=") {
			return value
		}
	}

	countryMode := strings.ToUpper(strings.TrimSpace(profile.PANICountry))
	country := countryMode
	if countryMode == "AUTO" {
		mcc := strings.TrimSpace(identity.HomeMCC)
		if mcc == "" {
			mcc = strings.TrimSpace(profile.RouteMCC)
		}
		country = vowifi.CountryCodeForMCC(mcc)
		if country == "" {
			if logger == nil {
				logger = slog.Default()
			}
			logger.Error("IMS PANI country code could not be derived",
				"category", "ims",
				"stage", "pani_country",
				"carrier_profile", profile.ID,
				"mcc", mcc,
			)
			return value
		}
	}
	if country == "" {
		return value
	}
	parts = append(parts, "")
	copy(parts[2:], parts[1:])
	parts[1] = "country=" + country
	return strings.Join(parts, ";")
}

// ueProvidedPANI removes the network-provided marker from a profile override.
// RFC 7315 reserves that marker for a trusted proxy; a UE must not assert it.
func ueProvidedPANI(value string) string {
	parts := strings.Split(strings.TrimSpace(value), ";")
	filtered := parts[:0]
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || strings.EqualFold(part, "network-provided") {
			continue
		}
		filtered = append(filtered, part)
	}
	return strings.Join(filtered, ";")
}

// MTU compatibility targets an outer path with MTU 1280. RFC 3261 §18.1.1
// requires TCP within 200 bytes of the effective path MTU. Budget for the
// maximum SWu ESP padding, IPv6 outer headers and, for the userspace path,
// NAT-T plus a SOCKS5 UDP header with an IPv6 destination.
func udpRegisterBudget(dataplaneMode string, innerIP net.IP) int {
	const (
		outerMTU        = 1280
		sipHeadroom     = 200
		ipv4Header      = 20
		ipv6Header      = 40
		udpHeader       = 8
		swuESPOverhead  = 8 + 16 + 15 + 2 + 16
		socks5UDPHeader = 22
	)
	budget := outerMTU - sipHeadroom - ipv6Header - swuESPOverhead - udpHeader
	if innerIP.To4() != nil {
		budget -= ipv4Header
	} else {
		budget -= ipv6Header
	}
	if dataplaneMode != "xfrm" {
		budget -= udpHeader + socks5UDPHeader
	}
	return budget
}

func imsESPOverhead(encryption string) int {
	// ESP header, trailer and ICV, plus padding and any CBC IV.
	const fixed = 8 + 2 + 12
	if encryption == "null" {
		return fixed + 3
	}
	return fixed + 16 + 15
}

func (session *Session) exchange(ctx context.Context, request []byte, cseq uint32) (*sipResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if session.runtimeStarted {
		return session.exchangeRuntime(ctx, request, sipTransactionKey{
			callID: session.callID,
			cseq:   cseq,
			method: "REGISTER",
		})
	}
	transactionDeadline := time.Now().Add(session.provider.config.TransactionTimeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(transactionDeadline) {
		transactionDeadline = contextDeadline
	}
	readUDP := session.protectedUDP
	protectedUDP := session.securityActive && session.transport == "udp" && readUDP != nil
	setReadDeadline := func(deadline time.Time) error {
		if err := session.conn.SetDeadline(deadline); err != nil {
			return fmt.Errorf("ims: set SIP transaction deadline: %w", err)
		}
		if protectedUDP {
			if err := readUDP.SetReadDeadline(deadline); err != nil {
				return fmt.Errorf("ims: set protected SIP receive deadline: %w", err)
			}
		}
		return nil
	}
	retransmitInterval := time.Duration(0)
	readDeadline := transactionDeadline
	if session.transport == "udp" {
		retransmitInterval = sipMessageRetransmitT1
		if candidate := time.Now().Add(retransmitInterval); candidate.Before(readDeadline) {
			readDeadline = candidate
		}
	}
	if err := setReadDeadline(readDeadline); err != nil {
		return nil, err
	}
	stopCancellation := context.AfterFunc(ctx, func() {
		_ = session.conn.SetDeadline(time.Now())
		if protectedUDP {
			_ = readUDP.SetReadDeadline(time.Now())
		}
	})
	defer stopCancellation()
	if _, err := session.conn.Write(request); err != nil {
		return nil, fmt.Errorf("ims: send SIP REGISTER: %w", err)
	}

	retransmissions := 0
	for {
		var response *sipResponse
		var err error
		if session.transport == "tcp" {
			response, err = readSIPResponse(session.reader)
		} else if protectedUDP {
			packet := make([]byte, 65535)
			var count int
			var remote *net.UDPAddr
			count, remote, err = readUDP.ReadFromUDP(packet)
			if err == nil && !session.validProtectedUDPSource(remote) {
				continue
			}
			if err == nil {
				response, err = parseSIPResponse(packet[:count])
			}
		} else {
			packet := make([]byte, 65535)
			var count int
			count, err = session.conn.Read(packet)
			if err == nil {
				response, err = parseSIPResponse(packet[:count])
			}
		}
		if err != nil {
			if contextErr := ctx.Err(); contextErr != nil {
				return nil, contextErr
			}
			var networkErr net.Error
			if retransmitInterval > 0 && errors.As(err, &networkErr) && networkErr.Timeout() &&
				time.Now().Before(transactionDeadline) {
				retransmitInterval *= 2
				if retransmitInterval > sipMessageRetransmitMax {
					retransmitInterval = sipMessageRetransmitMax
				}
				nextDeadline := time.Now().Add(retransmitInterval)
				if nextDeadline.After(transactionDeadline) {
					nextDeadline = transactionDeadline
				}
				// The previous read deadline has already expired and net.Conn applies
				// it to writes too. Extend it before retransmitting.
				if deadlineErr := setReadDeadline(nextDeadline); deadlineErr != nil {
					return nil, deadlineErr
				}
				if _, writeErr := session.conn.Write(request); writeErr != nil {
					return nil, fmt.Errorf("ims: retransmit SIP REGISTER: %w", writeErr)
				}
				retransmissions++
				session.provider.config.Logger.Debug("IMS SIP REGISTER retransmitted",
					"carrier_profile", vowifi.ResolveCarrierProfile(session.request.Identity).ID,
					"transport", session.transport, "attempt", retransmissions)
				continue
			}
			return nil, fmt.Errorf("ims: receive SIP REGISTER response: %w", err)
		}
		if !strings.EqualFold(strings.TrimSpace(response.value("Call-ID")), session.callID) {
			continue
		}
		responseCSeq, method, err := cseqNumber(response.value("CSeq"))
		if err != nil || responseCSeq != cseq || method != "REGISTER" {
			continue
		}
		if response.StatusCode >= 100 && response.StatusCode < 200 {
			retransmitInterval = 0
			if err := setReadDeadline(transactionDeadline); err != nil {
				return nil, err
			}
			continue
		}
		return response, nil
	}
}

// applyRegistrationEvidence records only the Contact and lifetime granted to
// this session and retains replay-protected credentials for its next refresh.
func (session *Session) applyRegistrationEvidence(response *sipResponse) error {
	if session.configuredSecurityMode() == SecurityRequired && !session.securityActive {
		session.evidence.Registered = false
		session.evidence.RegistrationState = "security_failed"
		return ErrIPSecAgreementRequired
	}
	associated := splitHeaderValues(response.values("P-Associated-URI"))
	contacts := splitHeaderValues(response.values("Contact"))
	serviceRoutes := splitHeaderValues(response.values("Service-Route"))
	registeredContact := session.selectRegisteredContact(contacts)
	smsConfirmed := strings.Contains(strings.ToLower(registeredContact), "+g.3gpp.smsip")
	// Other registered devices may have longer grants; only our selected
	// Contact determines this session's renewal deadline.
	expiry := registrationExpiry(response, []string{registeredContact}, session.provider.config.RegistrationExpiry)
	if expiry <= 0 {
		session.evidence.Registered = false
		session.evidence.RegistrationState = "rejected_zero_expiry"
		session.evidence.LastSIPCode = response.StatusCode
		session.clearAuthentication()
		return fmt.Errorf("%w: registrar granted zero expiry", ErrRegistrationRejected)
	}
	session.expiresAt = time.Now().Add(expiry)
	session.smsContactConfirmed = smsConfirmed
	// A successful registration may be for SMS only. Report the feature
	// tags echoed for our contact without logging the subscriber or address.
	contact := strings.ToLower(registeredContact)
	session.imsLogger().Info("IMS registered contact capabilities", "category", "vowifi",
		"device_id", session.request.DeviceID, "transport", session.transport,
		"contact_found", registeredContact != "", "audio", strings.Contains(contact, ";audio"),
		"mmtel", strings.Contains(contact, "icsi.mmtel"), "smsip", smsConfirmed,
		"inbound_tcp", session.securityActive && session.protectedTCP != nil,
		"inbound_udp", session.securityActive && session.protectedUDP != nil)
	session.evidence = vowifi.IMSEvidence{
		Registered:           true,
		RegistrationState:    "registered",
		PAssociatedURI:       append([]string(nil), associated...),
		AssociatedIdentities: append([]string(nil), associated...),
		RegisteredContact:    registeredContact,
		ServiceRoute:         append([]string(nil), serviceRoutes...),
		Transport:            session.transport,
		LastSIPCode:          response.StatusCode,
		SecurityMode:         session.effectiveSecurityMode(),
		SecurityVerified:     session.securityActive,
	}
	// Keep qop=auth digest state for registration refreshes. Its
	// nonce count advances for each request, so a refresh does not replay the
	// authenticated REGISTER. Clearing it here forces a new AKA challenge and
	// can make an established ipsec-3gpp session fail with SIP 494.
	if session.auth != nil && !strings.EqualFold(session.auth.challenge.QOP, "auth") {
		session.clearAuthentication()
	}
	return nil
}

func (session *Session) refreshLoop() {
	defer close(session.refreshDone)
	for {
		session.mu.Lock()
		if session.closed || !session.evidence.Registered {
			session.mu.Unlock()
			return
		}
		delay := refreshDelay(time.Until(session.expiresAt))
		session.mu.Unlock()

		timer := time.NewTimer(delay)
		select {
		case <-session.refreshContext.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return
		case <-timer.C:
		}
		if err := session.refreshOnce(session.refreshContext); err != nil {
			session.publishFailure(err)
			return
		}
	}
}

func refreshDelay(remaining time.Duration) time.Duration {
	if remaining <= 0 {
		return 0
	}
	delay := remaining * 4 / 5
	if remaining > time.Minute && delay > remaining-30*time.Second {
		delay = remaining - 30*time.Second
	}
	if delay < 100*time.Millisecond {
		delay = 100 * time.Millisecond
	}
	return delay
}

func (session *Session) refreshOnce(ctx context.Context) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	switch {
	case session.closed:
		return ErrSessionClosed
	case !session.evidence.Registered:
		return vowifi.ErrIMSNotRegistered
	}
	response, err := session.register(ctx, int(session.provider.config.RegistrationExpiry/time.Second))
	if err != nil {
		session.failRefresh()
		return fmt.Errorf("ims: refresh registration: %w", err)
	}
	if response.StatusCode != 200 {
		session.failRefresh()
		return fmt.Errorf("ims: refresh registration returned SIP %d", response.StatusCode)
	}
	if err := session.applyRegistrationEvidence(response); err != nil {
		session.failRefresh()
		return err
	}
	return nil
}

func (session *Session) failRefresh() {
	session.evidence.Registered = false
	session.evidence.RegistrationState = "refresh_failed"
	session.smsContactConfirmed = false
	session.expiresAt = time.Time{}
	session.clearAuthentication()
}

func (session *Session) publishFailure(err error) {
	if err == nil {
		return
	}
	session.failureOnce.Do(func() {
		session.failures <- err
	})
}

func (session *Session) Failures() <-chan error {
	return session.failures
}

func (session *Session) clearAuthentication() {
	if session.auth == nil {
		return
	}
	for index := range session.auth.response {
		session.auth.response[index] = 0
	}
	session.auth = nil
}

func registrationExpiry(response *sipResponse, contacts []string, fallback time.Duration) time.Duration {
	for _, contact := range contacts {
		if seconds, ok := parameterSeconds(contact, "expires"); ok {
			return boundedExpiry(seconds)
		}
	}
	if seconds, err := strconv.Atoi(strings.TrimSpace(response.value("Expires"))); err == nil {
		return boundedExpiry(seconds)
	}
	return fallback
}

func parameterSeconds(value string, name string) (int, bool) {
	lower := strings.ToLower(value)
	needle := strings.ToLower(name) + "="
	index := strings.Index(lower, needle)
	if index < 0 {
		return 0, false
	}
	start := index + len(needle)
	end := start
	for end < len(value) && value[end] >= '0' && value[end] <= '9' {
		end++
	}
	if end == start {
		return 0, false
	}
	seconds, err := strconv.Atoi(value[start:end])
	return seconds, err == nil
}

func boundedExpiry(seconds int) time.Duration {
	if seconds <= 0 {
		return 0
	}
	expiry := time.Duration(seconds) * time.Second
	if expiry > 24*time.Hour {
		return 24 * time.Hour
	}
	return expiry
}

func (session *Session) Evidence() vowifi.IMSEvidence {
	session.mu.Lock()
	defer session.mu.Unlock()
	evidence := cloneEvidence(session.evidence)
	if session.closed {
		evidence.Registered = false
		evidence.RegistrationState = "closed"
	} else if evidence.Registered && !session.expiresAt.IsZero() && !time.Now().Before(session.expiresAt) {
		evidence.Registered = false
		evidence.RegistrationState = "expired"
	}
	return evidence
}

func (session *Session) EnableSMS(ctx context.Context) (vowifi.SMSEvidence, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return vowifi.SMSEvidence{}, err
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	// This method is deliberately evidence-only. It never sends SIP MESSAGE,
	// modem CMGS commands, or any dial request. A registrar-confirmed feature
	// tag on this session's own Contact is the minimum readiness proof.
	switch {
	case session.closed:
		return vowifi.SMSEvidence{}, ErrSessionClosed
	case !session.evidence.Registered:
		return vowifi.SMSEvidence{}, vowifi.ErrIMSNotRegistered
	case !session.expiresAt.IsZero() && !time.Now().Before(session.expiresAt):
		return vowifi.SMSEvidence{}, ErrRegistrationExpired
	case !session.smsCapabilityReady():
		return vowifi.SMSEvidence{Ready: false}, ErrSMSCapabilityNotConfirmed
	default:
		return vowifi.SMSEvidence{Ready: true}, nil
	}
}

func (session *Session) smsCapabilityReady() bool {
	if session.smsContactConfirmed {
		return true
	}
	profile := vowifi.ResolveCarrierProfile(session.request.Identity)
	if profile.AllowSMSWithoutContactConfirmation {
		session.provider.config.Logger.Warn("IMS SMS capability was not confirmed by registrar; proceeding because carrier profile permits it",
			"device_id", session.request.DeviceID,
			"carrier_profile", profile.ID,
			"match_source", profile.MatchSource)
		return true
	}
	return false
}

func (session *Session) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	session.refreshCancel()
	select {
	case <-session.refreshDone:
	case <-ctx.Done():
		_ = session.conn.Close()
		<-session.refreshDone
	}

	session.mu.Lock()
	if session.closed {
		session.mu.Unlock()
		return nil
	}
	var unregisterErr error
	if session.evidence.Registered && ctx.Err() == nil {
		response, err := session.register(ctx, 0)
		if err != nil {
			unregisterErr = err
		} else if response.StatusCode != 200 {
			unregisterErr = fmt.Errorf("ims: SIP deregistration returned %d", response.StatusCode)
		}
	}
	session.closed = true
	session.evidence.Registered = false
	session.evidence.RegistrationState = "closed"
	session.smsContactConfirmed = false
	session.clearAuthentication()
	session.mu.Unlock()
	session.callMu.Lock()
	for _, call := range session.calls {
		if call.media != nil {
			_ = call.media.Close()
		}
	}
	session.callMu.Unlock()
	session.ussiMu.Lock()
	for id := range session.ussiDialogs {
		delete(session.ussiDialogs, id)
	}
	session.ussiMu.Unlock()
	var cleanupErrors []error
	if unregisterErr != nil {
		cleanupErrors = append(cleanupErrors, unregisterErr)
	}
	// Runtime receive loops block in Read/Accept. Close every socket before
	// waiting for those goroutines; waiting first deadlocks VoWiFi shutdown and
	// leaves the modem permanently in CFUN=4.
	if err := session.conn.Close(); err != nil {
		cleanupErrors = append(cleanupErrors, err)
	}
	if session.protectedTCP != nil {
		if err := session.protectedTCP.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			cleanupErrors = append(cleanupErrors, err)
		}
	}
	if session.protectedUDP != nil {
		if err := session.protectedUDP.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			cleanupErrors = append(cleanupErrors, err)
		}
	}
	session.closeInboundConnections()
	session.receiveDone.Wait()
	if session.ipsecHandle != nil {
		// XFRM teardown is local and must still run when SIP deregistration has
		// consumed the caller's deadline. Use a fresh bounded context so a
		// service restart or Profile switch cannot strand the previous SIM's
		// transport-mode policies in the kernel.
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := session.ipsecHandle.Close(cleanupContext)
		cleanupCancel()
		if err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
	}
	return errors.Join(cleanupErrors...)
}

func cloneEvidence(evidence vowifi.IMSEvidence) vowifi.IMSEvidence {
	evidence.PAssociatedURI = append([]string(nil), evidence.PAssociatedURI...)
	evidence.AssociatedIdentities = append([]string(nil), evidence.AssociatedIdentities...)
	evidence.ServiceRoute = append([]string(nil), evidence.ServiceRoute...)
	return evidence
}

func randomHex(size int) (string, error) {
	value := make([]byte, size)
	if _, err := rand.Read(value); err != nil {
		return "", fmt.Errorf("ims: create random SIP identifier: %w", err)
	}
	return hex.EncodeToString(value), nil
}

// stableInstanceUUID derives a UUIDv5 from the RFC 9562 URL namespace and a
// VoCat-specific identity name. IMEI validation matches the existing GSMA form:
// exactly 15 ASCII digits after trimming, without additional checksum rules.
func stableInstanceUUID(request vowifi.IMSRequest) (string, error) {
	imei := strings.TrimSpace(request.Identity.IMEI)
	deviceID := strings.TrimSpace(request.DeviceID)
	imsi := strings.TrimSpace(request.Identity.IMSI)
	var name string
	switch {
	case digitsBetween(imei, 15, 15):
		name = "urn:vocat:sip-instance:imei:" + imei
	case deviceID != "":
		// Production orchestration supplies the configured device ID. This
		// fallback remains stable only while that configuration is unchanged.
		name = "urn:vocat:sip-instance:device-id:" + deviceID
	case digitsBetween(imsi, 5, 16):
		// Legacy direct Provider callers may supply only a SIM identity;
		// deriveIdentities already requires a valid IMSI. Preserve this contract
		// without randomness, but this last resort is SIM-, not hardware-bound.
		name = "urn:vocat:sip-instance:imsi:" + imsi
	default:
		return "", errors.New("ims: stable SIP instance requires a valid IMEI, DeviceID, or IMSI")
	}
	// RFC URL namespace: 6ba7b811-9dad-11d1-80b4-00c04fd430c8.
	namespace := [16]byte{0x6b, 0xa7, 0xb8, 0x11, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8}
	hash := sha1.New() // UUIDv5 requires SHA-1; this is not an authentication secret.
	_, _ = hash.Write(namespace[:])
	_, _ = hash.Write([]byte(name))
	uuid := hash.Sum(nil)[:16]
	uuid[6] = (uuid[6] & 0x0f) | 0x50
	uuid[8] = (uuid[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", uuid[:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:]), nil
}

func addressHost(address net.Addr) string {
	if address == nil {
		return "localhost"
	}
	host, _, err := net.SplitHostPort(address.String())
	if err == nil {
		return strings.Trim(host, "[]")
	}
	return strings.Trim(address.String(), "[]")
}

func addressIP(address net.Addr) net.IP {
	host := addressHost(address)
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return nil
	}
	return append(net.IP(nil), ip...)
}

func digitsBetween(value string, minimum int, maximum int) bool {
	if len(value) < minimum || len(value) > maximum {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

var _ vowifi.IMSProvider = (*Provider)(nil)
var _ vowifi.IMSSession = (*Session)(nil)
var _ vowifi.RuntimeFailureNotifier = (*Session)(nil)
