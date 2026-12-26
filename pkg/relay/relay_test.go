package relay

import (
	"testing"
)

func TestEmbeddedTURN_Lifecycle(t *testing.T) {
	turnSrv, err := NewEmbeddedTURN(TURNConfig{
		PublicIP: "127.0.0.1",
		Port:     0, // ephemeral port
		Realm:    "test.local",
		Users: map[string]string{
			"testuser": "testpass",
		},
	})
	if err != nil {
		t.Fatalf("failed to start embedded TURN: %v", err)
	}

	if turnSrv.Addr() == "" {
		t.Fatalf("expected non-empty turn address")
	}

	err = turnSrv.Close()
	if err != nil {
		t.Fatalf("failed to close embedded TURN: %v", err)
	}
}

func TestEmbeddedTURN_RESTCredentials(t *testing.T) {
	secret := "unicompute-super-secret-key-2026"
	username := "volunteer-node-42"
	user, pw := GenerateRESTCredentials(username, secret, 3600)

	if pw == secret {
		t.Fatalf("password must be HMAC-SHA1 digest, not raw secret")
	}
	if len(pw) == 0 {
		t.Fatalf("expected non-empty HMAC-SHA1 password")
	}

	turnSrv, err := NewEmbeddedTURN(TURNConfig{
		PublicIP: "127.0.0.1",
		Port:     0,
		Realm:    "unicompute.org",
		Secret:   secret,
	})
	if err != nil {
		t.Fatalf("failed to start TURN with secret: %v", err)
	}
	defer turnSrv.Close()

	if turnSrv.Addr() == "" {
		t.Fatalf("expected active turn address")
	}
	_ = user
}

func TestEmbeddedTURN_Validation(t *testing.T) {
	if _, err := NewEmbeddedTURN(TURNConfig{
		PublicIP: "not-an-ip",
		Port:     0,
		Users:    map[string]string{"u": "p"},
	}); err == nil {
		t.Fatalf("expected invalid PublicIP to return error")
	}

	if _, err := NewEmbeddedTURN(TURNConfig{
		PublicIP: "127.0.0.1",
		Port:     0,
		MinPort:  50000,
		MaxPort:  49999,
		Users:    map[string]string{"u": "p"},
	}); err == nil {
		t.Fatalf("expected MinPort > MaxPort to return error")
	}

	if _, err := NewEmbeddedTURN(TURNConfig{
		PublicIP: "127.0.0.1",
		Port:     0,
		MinPort:  80,
		MaxPort:  49252,
		Users:    map[string]string{"u": "p"},
	}); err == nil {
		t.Fatalf("expected MinPort < 1024 to return error")
	}
}
