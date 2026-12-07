package daemonlisten

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestListenReplacesAnOldUnixSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.sock")
	if err := os.WriteFile(path, []byte("left by an earlier daemon"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !IsUnix(UnixAddrPrefix+path) || IsUnix("127.0.0.1:0") {
		t.Error("IsUnix does not tell the two address forms apart")
	}
	listener, err := Listen(UnixAddrPrefix + path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode())
	}
	connection, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	_ = connection.Close()
}

func TestListenOpensTCP(t *testing.T) {
	listener, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if listener.Addr().Network() != "tcp" {
		t.Errorf("network = %s", listener.Addr().Network())
	}
}
