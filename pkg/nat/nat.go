package nat

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pion/stun/v3"
	"github.com/unicompute/obj1/internal/iceurl"
)

// NATType classifies the type of NAT or direct connection.
type NATType string

const (
	NATTypeOpenDirect          NATType = "Open/Direct"
	NATTypeFullCone            NATType = "Full Cone NAT"
	NATTypeEndpointIndependent NATType = "Endpoint-Independent Cone NAT (filtering unverified)"
	NATTypeRestrictedCone      NATType = "Restricted Cone NAT"
	NATTypePortRestricted      NATType = "Port Restricted Cone NAT"
	NATTypeSymmetric           NATType = "Symmetric NAT"
	NATTypeUnknown             NATType = "Unknown"
)

// RFC 6598: Carrier-Grade NAT prefix 100.64.0.0/10 (100.64.0.0 to 100.127.255.255)
var cgnatNet = func() *net.IPNet {
	_, ipNet, _ := net.ParseCIDR("100.64.0.0/10")
	return ipNet
}()

// Private IPv4 ranges (RFC 1918)
var privateNets = func() []*net.IPNet {
	cidrs := []string{
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"127.0.0.0/8",
	}
	var nets []*net.IPNet
	for _, cidr := range cidrs {
		_, n, _ := net.ParseCIDR(cidr)
		nets = append(nets, n)
	}
	return nets
}()

// NATReport encapsulates comprehensive dual-stack NAT classification and diagnostics.
type NATReport struct {
	IPv4Supported      bool      `json:"ipv4_supported"`
	IPv6Supported      bool      `json:"ipv6_supported"`
	IsBehindCGNAT      bool      `json:"is_behind_cgnat"`
	NATType            NATType   `json:"nat_type"`
	LocalIPv4s         []string  `json:"local_ipv4s"`
	LocalIPv6s         []string  `json:"local_ipv6s"`
	PublicIPv4         string    `json:"public_ipv4,omitempty"`
	PublicIPv6         string    `json:"public_ipv6,omitempty"`
	HolePunchFeasible  bool      `json:"hole_punch_feasible"`
	RequiresRelay      bool      `json:"requires_relay"`
	FilteredInterfaces []string  `json:"filtered_interfaces,omitempty"`
	Timestamp          time.Time `json:"timestamp"`
}

// IsCGNAT checks if an IP belongs to RFC 6598 Carrier-Grade NAT space (100.64.0.0/10).
func IsCGNAT(ip net.IP) bool {
	if ip == nil {
		return false
	}
	// Normalize IPv4-in-IPv6 to 4 bytes
	if ip4 := ip.To4(); ip4 != nil {
		return cgnatNet.Contains(ip4)
	}
	return false
}

// IsPrivateIPv4 checks if an IP belongs to standard private network ranges (RFC 1918).
func IsPrivateIPv4(ip net.IP) bool {
	if ip == nil {
		return false
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	for _, n := range privateNets {
		if n.Contains(ip4) {
			return true
		}
	}
	return false
}

// IsVirtualInterface returns true if the network interface name indicates
// a virtual or tunneling adapter (e.g., Hyper-V, WSL, Docker, VPN, WireGuard, TAP).
// Section 6.3: "Hyper-V, WSL, Docker and VPN adapters each generate an unroutable host candidate,
// wasting connectivity checks. Fix: SetInterfaceFilter"
func IsVirtualInterface(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "lo" {
		return true
	}

	virtualPrefixes := []string{
		"br-",
		"veth",
		"virbr",
		"docker",
		"cni",
		"flannel",
		"podman",
		"tailscale",
		"utun",
		"wg",
		"tun",
		"tap",
		"vboxnet",
		"vmnet",
	}
	for _, prefix := range virtualPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}

	virtualKeywords := []string{
		"vethernet",  // Hyper-V & WSL virtual switches on Windows
		"vmware",     // VMware
		"virtualbox", // VirtualBox
		"openvpn",    // OpenVPN
		"wireguard",  // WireGuard adapter
		"teredo",     // Teredo tunneling
		"isatap",     // ISATAP
		"npcap",      // Npcap loopback
		"loopback",   // Loopback
	}
	for _, kw := range virtualKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// InterfaceFilter produces a filter function suitable for Pion SettingEngine.SetInterfaceFilter.
func InterfaceFilter() func(string) bool {
	return func(name string) bool {
		// Return true if interface should be accepted, false to filter out.
		return !IsVirtualInterface(name)
	}
}

// IsTransientSocketError checks for Windows-specific network reset errors
// Section 6.4: SIO_UDP_NETRESET / WSAENETRESET (10052, 10054).
// Hole punching sends to peers before they listen; ICMP unreachables must be treated as transient.
func IsTransientSocketError(err error) bool {
	if err == nil {
		return false
	}
	if isTransientErrno(err) {
		return true
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "i/o timeout") {
		return false
	}
	return strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "network reset") ||
		strings.Contains(lower, "wsaeconnreset") ||
		strings.Contains(lower, "wsaenetreset") ||
		strings.Contains(lower, "(10054)") ||
		strings.Contains(lower, "(10052)")
}

// Classifier coordinates dual-stack STUN probing and NAT characterization.
type Classifier struct {
	mu           sync.Mutex
	stunServers4 []string
	stunServers6 []string
}

// cleanSTUNAddr normalizes a STUN host:port address by removing URL schemes and defaulting the port if omitted.
func cleanSTUNAddr(addr string) string {
	return iceurl.CleanHostPort(addr, "3478")
}

// NewClassifier creates a new NAT classifier.
func NewClassifier(stunServers4 []string, stunServers6 []string) *Classifier {
	if len(stunServers4) == 0 {
		stunServers4 = []string{
			"stun.l.google.com:19302",
			"stun1.l.google.com:19302",
		}
	}
	var cleanV4, cleanV6 []string
	for _, s := range stunServers4 {
		for _, part := range strings.Split(s, ",") {
			c := cleanSTUNAddr(part)
			if c != "" {
				cleanV4 = append(cleanV4, c)
			}
		}
	}
	for _, s := range stunServers6 {
		for _, part := range strings.Split(s, ",") {
			c := cleanSTUNAddr(part)
			if c != "" {
				cleanV6 = append(cleanV6, c)
			}
		}
	}
	return &Classifier{
		stunServers4: cleanV4,
		stunServers6: cleanV6,
	}
}

// ProbeSTUNWithConn sends a STUN binding request over an existing PacketConn to test mapping.
func ProbeSTUNWithConn(ctx context.Context, conn net.PacketConn, serverAddr string) (*stun.XORMappedAddress, error) {
	cleanedAddr := cleanSTUNAddr(serverAddr)
	netFam := "udp"
	if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok && ua.IP != nil {
		if ua.IP.To4() != nil {
			netFam = "udp4"
		} else {
			netFam = "udp6"
		}
	}
	rAddr, err := net.ResolveUDPAddr(netFam, cleanedAddr)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve STUN server %s: %w", serverAddr, err)
	}

	msg := stun.MustBuild(stun.TransactionID, stun.BindingRequest)
	if _, err := conn.WriteTo(msg.Raw, rAddr); err != nil {
		return nil, fmt.Errorf("failed to send STUN request to %s: %w", serverAddr, err)
	}

	buf := make([]byte, 1500)
	deadline := time.Now().Add(3 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}

	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		_ = conn.SetReadDeadline(deadline)
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			if IsTransientSocketError(err) && time.Now().Before(deadline) {
				continue
			}
			return nil, err
		}

		res := new(stun.Message)
		res.Raw = make([]byte, n)
		copy(res.Raw, buf[:n])
		if err := res.Decode(); err != nil {
			continue
		}

		if res.TransactionID != msg.TransactionID {
			continue
		}

		if res.Type == stun.BindingSuccess {
			var mappedAddr stun.XORMappedAddress
			if err := mappedAddr.GetFrom(res); err != nil {
				return nil, err
			}
			return &mappedAddr, nil
		}
	}
}

// ProbeSTUN performs a single STUN binding request using the specified network family ("udp4" or "udp6").
func ProbeSTUN(ctx context.Context, network string, serverAddr string) (*stun.XORMappedAddress, error) {
	conn, err := net.ListenPacket(network, ":0")
	if err != nil {
		return nil, fmt.Errorf("failed to create packet socket: %w", err)
	}
	defer conn.Close()

	if udpConn, ok := conn.(*net.UDPConn); ok {
		// Section 6.4: UDP socket buffers may be silently clamped. Call SetReadBuffer.
		_ = udpConn.SetReadBuffer(512 * 1024)
	}

	return ProbeSTUNWithConn(ctx, conn, serverAddr)
}

// Classify gathers interface information, tests IPv4 and IPv6 STUN, and derives the NAT report.
func (c *Classifier) Classify(ctx context.Context) (*NATReport, error) {
	report := &NATReport{
		NATType:   NATTypeUnknown,
		Timestamp: time.Now(),
	}

	// 1. Enumerate and filter physical network interfaces
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			if IsVirtualInterface(iface.Name) {
				report.FilteredInterfaces = append(report.FilteredInterfaces, iface.Name)
				continue
			}

			addrs, aErr := iface.Addrs()
			if aErr != nil {
				continue
			}

			for _, addr := range addrs {
				var ip net.IP
				switch v := addr.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}

				if ip == nil || ip.IsLoopback() {
					continue
				}

				if ip4 := ip.To4(); ip4 != nil {
					report.LocalIPv4s = append(report.LocalIPv4s, ip4.String())
					report.IPv4Supported = true
					if IsCGNAT(ip4) {
						report.IsBehindCGNAT = true
					}
				} else {
					if ip.IsGlobalUnicast() {
						report.LocalIPv6s = append(report.LocalIPv6s, ip.String())
						report.IPv6Supported = true
					}
				}
			}
		}
	}

	// 2 & 3. Run IPv4 dual-STUN and IPv6 STUN probes concurrently so an unreachable IPv4 server cannot starve IPv6.
	type v4ProbeResult struct {
		mapped1     *stun.XORMappedAddress
		mapped2     *stun.XORMappedAddress
		publicIPv4  string
		supported   bool
		behindCGNAT bool
	}
	type v6ProbeResult struct {
		publicIPv6 string
		supported  bool
	}

	var (
		v4Res v4ProbeResult
		v6Res v6ProbeResult
		wg    sync.WaitGroup
	)

	if len(c.stunServers4) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			connV4, err := net.ListenPacket("udp4", ":0")
			if err != nil {
				return
			}
			defer connV4.Close()
			if udpConn, ok := connV4.(*net.UDPConn); ok {
				_ = udpConn.SetReadBuffer(512 * 1024)
			}

			ctxV4, cancelV4 := context.WithTimeout(ctx, 3*time.Second)
			mapped1, err1 := ProbeSTUNWithConn(ctxV4, connV4, c.stunServers4[0])
			cancelV4()
			if err1 == nil && mapped1 != nil {
				v4Res.mapped1 = mapped1
				v4Res.publicIPv4 = mapped1.IP.String()
				v4Res.supported = true
				if IsCGNAT(mapped1.IP) {
					v4Res.behindCGNAT = true
				}
			}

			// Probe second server FROM THE SAME LOCAL SOCKET to test Endpoint-Independent (Cone) vs Endpoint-Dependent (Symmetric)
			if len(c.stunServers4) > 1 && v4Res.mapped1 != nil {
				ctxV4_2, cancelV4_2 := context.WithTimeout(ctx, 3*time.Second)
				mapped2, err2 := ProbeSTUNWithConn(ctxV4_2, connV4, c.stunServers4[1])
				cancelV4_2()
				if err2 == nil && mapped2 != nil {
					v4Res.mapped2 = mapped2
				}
			}
		}()
	}

	if len(c.stunServers6) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			connV6, err := net.ListenPacket("udp6", ":0")
			if err != nil {
				return
			}
			defer connV6.Close()
			ctxV6, cancelV6 := context.WithTimeout(ctx, 3*time.Second)
			mapped6, err6 := ProbeSTUNWithConn(ctxV6, connV6, c.stunServers6[0])
			cancelV6()
			if err6 == nil && mapped6 != nil {
				v6Res.publicIPv6 = mapped6.IP.String()
				v6Res.supported = true
			}
		}()
	}

	wg.Wait()

	mappedV4_1 := v4Res.mapped1
	mappedV4_2 := v4Res.mapped2
	if v4Res.publicIPv4 != "" {
		report.PublicIPv4 = v4Res.publicIPv4
	}
	if v4Res.supported {
		report.IPv4Supported = true
	}
	if v4Res.behindCGNAT {
		report.IsBehindCGNAT = true
	}
	if v6Res.publicIPv6 != "" {
		report.PublicIPv6 = v6Res.publicIPv6
	}
	if v6Res.supported {
		report.IPv6Supported = true
	}

	// 4. Determine NAT classification
	ipv6STUNSucceeded := report.PublicIPv6 != ""
	if mappedV4_1 == nil && !ipv6STUNSucceeded {
		// No STUN response succeeded on IPv4 or IPv6 -> NAT type cannot be determined
		report.NATType = NATTypeUnknown
		report.HolePunchFeasible = false
		report.RequiresRelay = true
		return report, nil
	}

	// Check if any local IP matches public IP
	isDirect := false
	if mappedV4_1 != nil {
		for _, localIP := range report.LocalIPv4s {
			if localIP == mappedV4_1.IP.String() {
				isDirect = true
				break
			}
		}
	} else if ipv6STUNSucceeded {
		for _, localIP6 := range report.LocalIPv6s {
			if localIP6 == report.PublicIPv6 {
				isDirect = true
				break
			}
		}
	}

	// Check dual-STUN port/IP variance BEFORE isDirect
	if mappedV4_1 != nil && mappedV4_2 != nil && (!mappedV4_1.IP.Equal(mappedV4_2.IP) || mappedV4_1.Port != mappedV4_2.Port) {
		// Mapping varies by destination IP/Port -> Symmetric NAT
		report.NATType = NATTypeSymmetric
		report.HolePunchFeasible = false
		report.RequiresRelay = true
	} else if isDirect {
		report.NATType = NATTypeOpenDirect
		report.HolePunchFeasible = true
		report.RequiresRelay = false
	} else if mappedV4_1 != nil && mappedV4_2 != nil {
		// Mapping is identical across different STUN destinations -> Endpoint-Independent Mapping (filtering unverified)
		report.NATType = NATTypeEndpointIndependent
		report.HolePunchFeasible = true
		report.RequiresRelay = false
	} else if report.IsBehindCGNAT {
		// Carrier Grade NAT typically assigns dynamic port bindings per destination
		report.NATType = NATTypePortRestricted
		report.HolePunchFeasible = ipv6STUNSucceeded // Only feasible via IPv6 if IPv6 STUN succeeded
		report.RequiresRelay = !ipv6STUNSucceeded
	} else {
		// Single STUN response without second-endpoint mapping or filtering probes
		report.NATType = NATTypePortRestricted
		report.HolePunchFeasible = true
		report.RequiresRelay = false
	}

	// Note on IPv6 bypass:
	// Direct IPv6 peer links bypass IPv4 CGNAT only when IPv6 STUN actually succeeded
	if ipv6STUNSucceeded {
		report.HolePunchFeasible = true
	}

	return report, nil
}
