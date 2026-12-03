package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const daemonUnavailable = "Could not connect to the Hearken daemon."

type controlEndpoint struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
	Cert  []byte `json:"cert"`
}

func controlPath() string { return filepath.Join(filepath.Dir(configPath()), "control.json") }

func openDaemonLock() (*os.File, error) {
	dir := filepath.Dir(configPath())
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return os.OpenFile(filepath.Join(dir, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0600)
}

func listenControl() (net.Listener, controlEndpoint, error) {
	var endpoint controlEndpoint
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, endpoint, err
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Unix(0, 0),
		NotAfter:     time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC),
		IPAddresses:  []net.IP{net.ParseIP(loopIP)},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	endpoint.Cert, err = x509.CreateCertificate(rand.Reader, cert, cert, public, private)
	if err != nil {
		return nil, endpoint, err
	}
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, endpoint, err
	}
	endpoint.Token = hex.EncodeToString(token[:])

	ln, err := net.Listen("tcp4", address(loopIP, 0))
	if err != nil {
		return nil, endpoint, err
	}
	endpoint.Port = ln.Addr().(*net.TCPAddr).Port
	if err := writePrivateJSON(controlPath(), endpoint); err != nil {
		ln.Close()
		return nil, endpoint, err
	}
	return tls.NewListener(ln, &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{endpoint.Cert}, PrivateKey: private}},
	}), endpoint, nil
}

func (a *App) serveControl(ln net.Listener, token string) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /rpc", func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "local authorization required", http.StatusForbidden)
			return
		}
		var req struct {
			M string            `json:"M"`
			A []json.RawMessage `json:"A"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"r": a.dispatch(req.M, req.A)})
	})
	server := &http.Server{Handler: mux, ReadTimeout: 5 * time.Second, IdleTimeout: 10 * time.Second}
	server.Serve(ln)
}

func (e controlEndpoint) url() string { return "https://" + address(loopIP, e.Port) + "/rpc" }

func (e controlEndpoint) client() (*http.Client, error) {
	if e.Port < 1 || e.Port > 65535 || len(e.Token) != 64 {
		return nil, fmt.Errorf("invalid local control endpoint")
	}
	cert, err := x509.ParseCertificate(e.Cert)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	// TLS verifies proof of the daemon's private key on this connection before
	// HTTP can write the bearer token or the request body. Use only this daemon's
	// certificate and never proxy or redirect a request to another endpoint.
	return &http.Client{
		Timeout: 8 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

func (a *App) rpc(method string, args ...any) json.RawMessage {
	data, err := os.ReadFile(controlPath())
	if err != nil {
		return nil
	}
	var endpoint controlEndpoint
	if err := json.Unmarshal(data, &endpoint); err != nil {
		return nil
	}
	client, err := endpoint.client()
	if err != nil {
		return nil
	}
	body, _ := json.Marshal(map[string]any{"M": method, "A": args})
	req, err := http.NewRequest(http.MethodPost, endpoint.url(), bytes.NewReader(body))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+endpoint.Token)
	resp, err := client.Do(req)
	if err != nil {
		logf("window rpc %s failed: %v", method, err)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var out struct{ R json.RawMessage }
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil
	}
	return out.R
}

func (a *App) rpcMessage(method string, args ...any) string {
	var reply string
	if err := json.Unmarshal(a.rpc(method, args...), &reply); err != nil {
		return daemonUnavailable
	}
	return reply
}
