package config

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

const defaultCheckpointShutdownGrace = 2 * time.Minute

// ServerConfig represents the [server] section
// This defines the ports that the server will listen on and default values
type ServerConfig struct {
	Ports          []string `toml:"ports" mapstructure:"ports"`       // List of port names to enable
	Port           int      `toml:"port" mapstructure:"port"`         // Default port number
	IP             string   `toml:"ip" mapstructure:"ip"`             // Default IP address
	Protocol       string   `toml:"protocol" mapstructure:"protocol"` // Default protocol
	Limit          int      `toml:"limit" mapstructure:"limit"`       // Default per-port admission limit
	User           string   `toml:"user" mapstructure:"user"`         // Default HTTP basic auth user
	Password       string   `toml:"password" mapstructure:"password"` // Default HTTP basic auth password
	Admin          []string `toml:"admin" mapstructure:"admin"`       // Default administrative networks
	AdminUser      string   `toml:"admin_user" mapstructure:"admin_user"`
	AdminPassword  string   `toml:"admin_password" mapstructure:"admin_password"`
	AllowedOrigins []string `toml:"allowed_origins" mapstructure:"allowed_origins"` // Exact browser origins allowed on HTTP/WS ports
	SecureGateway  []string `toml:"secure_gateway" mapstructure:"secure_gateway"`   // Default trusted proxy networks
	SSLCiphers     string   `toml:"ssl_ciphers" mapstructure:"ssl_ciphers"`
	// MaxConnections is the process-wide ceiling on concurrent HTTP + WebSocket
	// connections. 0 keeps the bounded built-in default; a negative value
	// disables the global cap (per-port limits still apply).
	MaxConnections int `toml:"max_connections" mapstructure:"max_connections"`

	CheckpointShutdownGrace *time.Duration `toml:"checkpoint_shutdown_grace" mapstructure:"checkpoint_shutdown_grace"`
}

// PortConfig represents individual port configurations like [port_rpc_admin_local]
// Each port section in the config becomes one of these structs
type PortConfig struct {
	// Basic port settings
	Port     int    `toml:"port" mapstructure:"port"`
	IP       string `toml:"ip" mapstructure:"ip"`
	Protocol string `toml:"protocol" mapstructure:"protocol"`
	Limit    int    `toml:"limit" mapstructure:"limit"` // Connections for HTTP/WS; concurrent requests for gRPC

	// HTTP Basic Authentication
	User     string `toml:"user" mapstructure:"user"`
	Password string `toml:"password" mapstructure:"password"`

	// Administrative access control
	Admin          []string `toml:"admin" mapstructure:"admin"`
	AdminUser      string   `toml:"admin_user" mapstructure:"admin_user"`
	AdminPassword  string   `toml:"admin_password" mapstructure:"admin_password"`
	AllowedOrigins []string `toml:"allowed_origins" mapstructure:"allowed_origins"`

	// Secure gateway (for proxies)
	SecureGateway []string `toml:"secure_gateway" mapstructure:"secure_gateway"`

	// SSL/TLS configuration
	SSLKey     string `toml:"ssl_key" mapstructure:"ssl_key"`
	SSLCert    string `toml:"ssl_cert" mapstructure:"ssl_cert"`
	SSLChain   string `toml:"ssl_chain" mapstructure:"ssl_chain"`
	SSLCiphers string `toml:"ssl_ciphers" mapstructure:"ssl_ciphers"`

	// WebSocket specific settings
	SendQueueLimit int `toml:"send_queue_limit" mapstructure:"send_queue_limit"`

	// WebSocket permessage-deflate extension options
	PermessageDeflate       bool `toml:"permessage_deflate" mapstructure:"permessage_deflate"`
	ClientMaxWindowBits     int  `toml:"client_max_window_bits" mapstructure:"client_max_window_bits"`
	ServerMaxWindowBits     int  `toml:"server_max_window_bits" mapstructure:"server_max_window_bits"`
	ClientNoContextTakeover bool `toml:"client_no_context_takeover" mapstructure:"client_no_context_takeover"`
	ServerNoContextTakeover bool `toml:"server_no_context_takeover" mapstructure:"server_no_context_takeover"`
	CompressLevel           int  `toml:"compress_level" mapstructure:"compress_level"`
	MemoryLevel             int  `toml:"memory_level" mapstructure:"memory_level"`
}

// HasPeer returns true if the port supports peer protocol
func (p PortConfig) HasPeer() bool {
	return strings.Contains(p.Protocol, "peer")
}

// HasGRPC returns true if the port supports the gRPC protocol
func (p PortConfig) HasGRPC() bool {
	return strings.Contains(p.Protocol, "grpc")
}

// BindAddress returns the full bind address (IP:Port). It uses a value
// receiver so it is callable directly on map elements (config.Ports[name]).
func (p PortConfig) BindAddress() string {
	if p.IP == "" {
		return ":0" // Invalid, but will be caught by validation
	}
	if p.Port == 0 {
		return p.IP + ":0"
	}
	return fmt.Sprintf("%s:%d", p.IP, p.Port)
}

// Validate performs validation on the port configuration
func (p *PortConfig) Validate() error {
	if p.Port == 0 {
		return errors.New("port number is required")
	}
	if p.Port < 1 || p.Port > 65535 {
		return fmt.Errorf("port number must be between 1 and 65535, got %d", p.Port)
	}
	if p.SendQueueLimit < 0 || p.SendQueueLimit > 65535 {
		return fmt.Errorf("send_queue_limit must be 0 (default) or between 1 and 65535, got %d", p.SendQueueLimit)
	}
	if p.Limit < 0 || p.Limit > 65535 {
		return fmt.Errorf("limit must be 0 (unlimited) or between 1 and 65535, got %d", p.Limit)
	}
	if p.IP == "" {
		return errors.New("IP address is required")
	}
	if p.Protocol == "" {
		return errors.New("protocol is required")
	}
	if (p.User == "") != (p.Password == "") {
		return errors.New("user and password must be configured together")
	}
	origins, err := NormalizeOrigins(p.AllowedOrigins)
	if err != nil {
		return err
	}
	p.AllowedOrigins = origins

	// Validate protocol combinations
	if err := p.validateProtocols(); err != nil {
		return err
	}

	// Validate compression settings
	if p.CompressLevel < 0 || p.CompressLevel > 9 {
		return fmt.Errorf("compress_level must be between 0 and 9, got %d", p.CompressLevel)
	}
	if p.MemoryLevel != 0 && (p.MemoryLevel < 1 || p.MemoryLevel > 9) {
		return fmt.Errorf("memory_level must be between 1 and 9, got %d", p.MemoryLevel)
	}

	// Validate window bits
	if p.ClientMaxWindowBits != 0 && (p.ClientMaxWindowBits < 9 || p.ClientMaxWindowBits > 15) {
		return fmt.Errorf("client_max_window_bits must be between 9 and 15, got %d", p.ClientMaxWindowBits)
	}
	if p.ServerMaxWindowBits != 0 && (p.ServerMaxWindowBits < 9 || p.ServerMaxWindowBits > 15) {
		return fmt.Errorf("server_max_window_bits must be between 9 and 15, got %d", p.ServerMaxWindowBits)
	}

	return nil
}

// validateProtocols validates that protocol combinations are valid
func (p *PortConfig) validateProtocols() error {
	protocols := parseProtocols(p.Protocol)

	hasWebSocket := false
	hasNonWebSocket := false
	peerCount := 0
	grpcCount := 0

	for _, protocol := range protocols {
		switch protocol {
		case "ws":
			hasWebSocket = true
		case "http":
			hasNonWebSocket = true
		case "https", "wss":
			return fmt.Errorf("%s protocol is unsupported because RPC listeners do not terminate TLS", protocol)
		case "peer":
			peerCount++
		case "grpc":
			grpcCount++
		default:
			return fmt.Errorf("unknown protocol: %s", protocol)
		}
	}

	if hasWebSocket && hasNonWebSocket {
		return errors.New("websocket and non-websocket protocols cannot be combined on the same port")
	}

	if peerCount > 1 {
		return errors.New("only one peer protocol can be specified per port")
	}

	// gRPC has its own listener and wire framing, so it cannot share a
	// port with HTTP/WS/peer — mirroring rippled's dedicated [port_grpc]
	// section (GRPCServer.cpp).
	if grpcCount > 0 && (hasWebSocket || hasNonWebSocket || peerCount > 0) {
		return errors.New("grpc protocol cannot be combined with other protocols on the same port")
	}
	if grpcCount > 0 && (p.SSLCert != "" || p.SSLKey != "") {
		return errors.New("ssl_cert and ssl_key are unsupported on a grpc port because RPC listeners do not terminate TLS")
	}

	return nil
}

// ParseAdminNets parses the Admin field entries into net.IPNet values.
// Bare IPs (without CIDR suffix) get /32 for IPv4 or /128 for IPv6.
// This matches rippled's parse_Port() in Port.cpp.
func (p *PortConfig) ParseAdminNets() ([]net.IPNet, error) {
	return parseCIDRList(p.Admin, "admin")
}

// ParseSecureGatewayNets parses the SecureGateway field into net.IPNet
// values. Mirrors rippled's secure_gateway parsing in
// ServerHandler.cpp:1139-1140 and Role.cpp:110-111: connections whose
// TCP peer falls in one of these networks have their X-Forwarded-For
// honoured for client-IP attribution and (when X-User is present) are
// promoted to RoleIdentified for resource-limit purposes. Admin
// promotion still requires the peer be in the admin list.
func (p *PortConfig) ParseSecureGatewayNets() ([]net.IPNet, error) {
	return parseCIDRList(p.SecureGateway, "secure_gateway")
}

// parseCIDRList parses a list of CIDR / bare-IP entries the way rippled's
// populate() in Port.cpp does:
//   - "0.0.0.0" and "::" are treated as match-all wildcards.
//   - Bare IPs are upgraded to /32 (IPv4) or /128 (IPv6).
//   - Non-canonical subnets like "10.1.2.3/24" are rejected; the entry
//     must already be the network address (rippled Port.cpp:180-201).
func parseCIDRList(entries []string, label string) ([]net.IPNet, error) {
	var nets []net.IPNet
	seen := make(map[string]struct{})
	add := func(n net.IPNet) {
		k := n.String()
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		nets = append(nets, n)
	}
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if !strings.Contains(entry, "/") {
			ip := net.ParseIP(entry)
			if ip == nil {
				return nil, fmt.Errorf("invalid %s IP: %s", label, entry)
			}
			if ip.IsUnspecified() {
				_, v4Wild, _ := net.ParseCIDR("0.0.0.0/0")
				_, v6Wild, _ := net.ParseCIDR("::/0")
				add(*v4Wild)
				add(*v6Wild)
				continue
			}
			if ip.To4() != nil {
				entry += "/32"
			} else {
				entry += "/128"
			}
		}
		ip, ipNet, err := net.ParseCIDR(entry)
		if err != nil {
			return nil, fmt.Errorf("invalid %s CIDR %q: %w", label, entry, err)
		}
		if !ip.Equal(ipNet.IP) {
			return nil, fmt.Errorf("invalid %s CIDR %q: host bits set; expected network address %s",
				label, entry, ipNet.String())
		}
		add(*ipNet)
	}
	return nets, nil
}

// IPInNets returns true if ip is contained in any of the given networks.
// Handles IPv4-mapped IPv6 addresses by normalizing to IPv4 first.
// This matches rippled's ipAllowed() in Role.cpp.
func IPInNets(ip net.IP, nets []net.IPNet) bool {
	// Normalize IPv4-mapped IPv6 (e.g. ::ffff:127.0.0.1) to plain IPv4
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// parseProtocols parses a comma- or space-separated protocol string
func parseProtocols(protocolStr string) []string {
	return strings.FieldsFunc(protocolStr, func(r rune) bool {
		return r == ',' || r == ' '
	})
}
