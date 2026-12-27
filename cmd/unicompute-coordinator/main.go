package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/unicompute/obj1/pkg/relay"
	"github.com/unicompute/obj1/pkg/signaling"
)

func getEnv(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}

func parseEnvInt(key string, fallback int) (int, error) {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		return 0, fmt.Errorf("invalid integer for %s=%q: %w", key, val, err)
	}
	return n, nil
}

func parseEnvBool(key string, fallback bool) (bool, error) {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return fallback, nil
	}
	b, err := strconv.ParseBool(strings.ToLower(val))
	if err != nil {
		return false, fmt.Errorf("invalid %s value %q: %w", key, val, err)
	}
	return b, nil
}

func validateConfig(turnPort, turnMinPort, turnMaxPort int, authToken string, insecureNoAuth bool) error {
	if turnPort < 0 || turnPort > 65535 {
		return fmt.Errorf("invalid TURN port %d: port must be in 0..65535", turnPort)
	}
	if turnMinPort < 0 || turnMinPort > 65535 || turnMaxPort < 0 || turnMaxPort > 65535 {
		return fmt.Errorf("invalid TURN port range %d-%d: ports must be in 0..65535", turnMinPort, turnMaxPort)
	}
	if turnMinPort > 0 && turnMinPort < 1024 {
		return fmt.Errorf("invalid TURN min port %d: privileged ports 1..1023 are not allowed", turnMinPort)
	}
	if turnMaxPort > 0 && turnMaxPort < 1024 {
		return fmt.Errorf("invalid TURN max port %d: privileged ports 1..1023 are not allowed", turnMaxPort)
	}
	if turnMinPort > 0 && turnMaxPort > 0 && turnMinPort > turnMaxPort {
		return fmt.Errorf("invalid TURN port range %d-%d: min port must be <= max port", turnMinPort, turnMaxPort)
	}
	if turnMinPort > 0 && turnMaxPort == 0 && turnMinPort > 49252 {
		return fmt.Errorf("invalid TURN port range %d-49252 (default max): min port must be <= 49252", turnMinPort)
	}
	if turnMinPort == 0 && turnMaxPort > 0 && turnMaxPort < 49152 {
		return fmt.Errorf("invalid TURN port range 49152-%d (default min): max port must be >= 49152", turnMaxPort)
	}
	if authToken == "" && !insecureNoAuth {
		return fmt.Errorf("cluster auth token is required: set -auth-token or UNICOMPUTE_AUTH_TOKEN, or pass -insecure-no-auth explicitly for local development")
	}
	return nil
}

func formatTURNURL(publicIP, port string) string {
	return "turn:" + net.JoinHostPort(publicIP, port)
}

func getEnvInt(key string, fallback int) int {
	n, err := parseEnvInt(key, fallback)
	if err != nil {
		log.Fatalf("[FATAL] %v\n", err)
	}
	return n
}

func main() {
	defaultListen := "0.0.0.0:8080"
	if p := os.Getenv("PORT"); p != "" {
		defaultListen = "0.0.0.0:" + p
	}
	defaultListen = getEnv("UNICOMPUTE_LISTEN", defaultListen)
	defaultPublicIP := getEnv("UNICOMPUTE_PUBLIC_IP", "127.0.0.1")
	defaultRealm := getEnv("UNICOMPUTE_REALM", "unicompute.edu")
	turnSecret := getEnv("UNICOMPUTE_TURN_SECRET", "")
	defaultTURNURL := getEnv("UNICOMPUTE_TURN_URL", "")
	defaultPinnedKeys := getEnv("UNICOMPUTE_PINNED_KEYS", "")
	defaultTURNMinPort := getEnvInt("UNICOMPUTE_TURN_MIN_PORT", 49152)
	defaultTURNMaxPort := getEnvInt("UNICOMPUTE_TURN_MAX_PORT", 49252)
	defaultEnableTURN := true
	if strings.TrimSpace(os.Getenv("UNICOMPUTE_TURN")) != "" {
		b, err := parseEnvBool("UNICOMPUTE_TURN", true)
		if err != nil {
			log.Fatalf("[FATAL] %v\n", err)
		}
		defaultEnableTURN = b
	} else if strings.TrimSpace(os.Getenv("ENABLE_TURN")) != "" {
		b, err := parseEnvBool("ENABLE_TURN", true)
		if err != nil {
			log.Fatalf("[FATAL] %v\n", err)
		}
		defaultEnableTURN = b
	}

	listenAddr := flag.String("listen", defaultListen, "Signaling server listen address")
	enableTURN := flag.Bool("turn", defaultEnableTURN, "Enable embedded TURN server")
	turnPort := flag.Int("turn-port", 3478, "Embedded TURN UDP port")
	turnMinPort := flag.Int("turn-min-port", defaultTURNMinPort, "Embedded TURN relay minimum UDP port")
	turnMaxPort := flag.Int("turn-max-port", defaultTURNMaxPort, "Embedded TURN relay maximum UDP port")
	turnRealm := flag.String("realm", defaultRealm, "TURN authentication realm")
	turnURLFlag := flag.String("turn-url", defaultTURNURL, "External or override TURN URL advertised to nodes when UNICOMPUTE_TURN_SECRET is set")
	publicIP := flag.String("public-ip", defaultPublicIP, "Public IP for TURN relay")
	authToken := flag.String("auth-token", os.Getenv("UNICOMPUTE_AUTH_TOKEN"), "Cluster auth secret token")
	insecureNoAuth := flag.Bool("insecure-no-auth", false, "Disable authentication for local dev")
	pinnedKeysPath := flag.String("pinned-keys", defaultPinnedKeys, "Optional JSON file path for persistent TOFU node public keys")

	flag.Parse()

	if err := validateConfig(*turnPort, *turnMinPort, *turnMaxPort, *authToken, *insecureNoAuth); err != nil {
		log.Fatalf("[FATAL] %v\n", err)
	}

	fmt.Println("===================================================================")
	fmt.Println(" UniCompute Signaling Hub & Coordinator Control Plane")
	fmt.Printf(" Listening on:  %s\n", *listenAddr)
	fmt.Printf(" Public IP:     %s\n", *publicIP)
	fmt.Printf(" Embedded TURN: %v (UDP :%d, Relay Ports %d-%d, Realm: %s)\n", *enableTURN, *turnPort, *turnMinPort, *turnMaxPort, *turnRealm)
	if *authToken != "" {
		fmt.Printf(" Auth Token:    [CONFIGURED]\n")
	} else {
		fmt.Printf(" Auth Token:    [DISABLED / INSECURE]\n")
	}
	fmt.Println(" Invariant CP-1: Control Plane is decoupled from Data Plane")
	fmt.Println("===================================================================")

	turnURL := strings.TrimSpace(*turnURLFlag)
	if *enableTURN {
		turnUser := os.Getenv("UNICOMPUTE_TURN_USER")
		turnPass := os.Getenv("UNICOMPUTE_TURN_PASS")
		users := make(map[string]string)
		if turnUser != "" && turnPass != "" {
			users[turnUser] = turnPass
		}

		if turnSecret == "" && len(users) == 0 {
			log.Println("[WARN] Embedded TURN enabled without credentials (set UNICOMPUTE_TURN_USER/UNICOMPUTE_TURN_PASS or UNICOMPUTE_TURN_SECRET). Skipping TURN startup.")
		} else {
			if *publicIP == "127.0.0.1" || *publicIP == "::1" {
				log.Printf("[WARN] Embedded TURN is configured with loopback public IP %q; remote peers will NOT be able to reach TURN allocations. Set -public-ip or UNICOMPUTE_PUBLIC_IP to your public IP.\n", *publicIP)
			}
			turnSrv, err := relay.NewEmbeddedTURN(relay.TURNConfig{
				Port:     *turnPort,
				Realm:    *turnRealm,
				PublicIP: *publicIP,
				Secret:   turnSecret,
				Users:    users,
				MinPort:  uint16(*turnMinPort),
				MaxPort:  uint16(*turnMaxPort),
			})
			if err != nil {
				log.Printf("[WARN] Failed to start embedded TURN: %v\n", err)
			} else {
				defer turnSrv.Close()
				log.Printf("[INFO] Embedded TURN server listening on UDP %s\n", turnSrv.Addr())
				if turnSecret != "" && turnURL == "" {
					actualPortStr := strconv.Itoa(*turnPort)
					if _, portStr, splitErr := net.SplitHostPort(turnSrv.Addr()); splitErr == nil && portStr != "" {
						actualPortStr = portStr
					} else if idx := strings.LastIndex(turnSrv.Addr(), ":"); idx != -1 {
						actualPortStr = turnSrv.Addr()[idx+1:]
					}
					turnURL = formatTURNURL(*publicIP, actualPortStr)
				}
			}
		}
	}

	hub, err := signaling.NewHubWithConfig(signaling.HubConfig{
		ListenAddr:     *listenAddr,
		AuthToken:      *authToken,
		PinnedKeysPath: *pinnedKeysPath,
		TURNURL:        turnURL,
		TURNSecret:     turnSecret,
	})
	if err != nil {
		log.Fatalf("[FATAL] Failed to start signaling hub: %v\n", err)
	}
	defer hub.Close()

	log.Printf("[INFO] Signaling WebSocket ready at %s\n", hub.URL())
	log.Printf("[INFO] Health check available at http://%s/health\n", hub.Addr())
	log.Printf("[INFO] Online nodes API at http://%s/api/nodes\n", hub.Addr())

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	<-sigCh

	log.Println("[INFO] Shutting down signaling hub...")
}
