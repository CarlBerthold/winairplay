package raop

import (
	"net"
	"os"
	"strconv"
	"testing"
)

func TestFetchEmbeddedPubKey(t *testing.T) {
	pub, err := FetchPubKey("")
	if err != nil {
		t.Fatalf("FetchPubKey failed: %v", err)
	}
	if pub.N.BitLen() != 2048 || pub.E != 65537 {
		t.Fatalf("unexpected RSA key: bits=%d e=%d", pub.N.BitLen(), pub.E)
	}
}

func TestLiveHandshakeOptional(t *testing.T) {
	addr := os.Getenv("RAOP_TEST_ADDR")
	if addr == "" {
		t.Skip("set RAOP_TEST_ADDR=host:port to run live handshake test")
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("invalid RAOP_TEST_ADDR: %v", err)
	}
	port, _ := strconv.Atoi(portStr)
	encrypt := os.Getenv("RAOP_TEST_NO_ENCRYPT") != "1"

	client, err := New(Config{
		Host:    host,
		Port:    port,
		Volume:  75,
		Encrypt: encrypt,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer client.Close()

	if err := client.Connect(); err != nil {
		t.Fatalf("Connect(encrypt=%v) failed: %v", encrypt, err)
	}
}
