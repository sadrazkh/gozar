package certs

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"

	"gozar/internal/model"
	"gozar/internal/testkit"
)

// acmeServer is just enough of RFC 8555 for one order at a time. It validates
// like a real CA, by connecting to the edge, but does not check signatures.
type acmeServer struct {
	*httptest.Server
	root          *authorityCert
	method        string // the only challenge offered
	httpAddr      string
	httpsAddr     string
	host, problem string
	valid         bool
	chain         []byte
}

func (a *acmeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var jws struct{ Payload string }
	_ = json.NewDecoder(r.Body).Decode(&jws)
	payload, _ := base64.RawURLEncoding.DecodeString(jws.Payload)
	reply := func(status int, location string, v any) {
		w.Header().Set("Replay-Nonce", fmt.Sprint(time.Now().UnixNano()))
		w.Header().Set("Content-Type", "application/json")
		if location != "" {
			w.Header().Set("Location", a.URL+location)
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	type obj = map[string]any
	challenge := func() obj {
		c := obj{"type": a.method, "url": a.URL + "/challenge", "token": "our-token", "status": "pending"}
		if a.valid {
			c["status"] = "valid"
		}
		return c
	}
	order := func() obj {
		o := obj{"status": "pending", "identifiers": []obj{{"type": "dns", "value": a.host}},
			"authorizations": []string{a.URL + "/authz"}, "finalize": a.URL + "/finalize"}
		if a.valid {
			o["status"] = "ready"
		}
		if a.chain != nil {
			o["status"], o["certificate"] = "valid", a.URL+"/cert"
		}
		return o
	}
	switch r.URL.Path {
	case "/dir":
		reply(200, "", obj{"newNonce": a.URL + "/nonce", "newAccount": a.URL + "/account", "newOrder": a.URL + "/order"})
	case "/nonce":
		reply(200, "", nil)
	case "/account":
		reply(201, "/account/1", obj{"status": "valid"})
	case "/order":
		var in struct{ Identifiers []struct{ Value string } }
		_ = json.Unmarshal(payload, &in)
		a.host = in.Identifiers[0].Value
		reply(201, "/order/1", order())
	case "/order/1":
		reply(200, "", order())
	case "/authz":
		st := "pending"
		if a.valid {
			st = "valid"
		}
		reply(200, "", obj{"status": st, "identifier": obj{"type": "dns", "value": a.host}, "challenges": []obj{challenge()}})
	case "/challenge":
		if err := a.validate(); err != nil {
			a.problem = err.Error()
			reply(403, "", obj{"type": "urn:ietf:params:acme:error:unauthorized", "detail": a.problem})
			return
		}
		a.valid = true
		reply(200, "", challenge())
	case "/finalize":
		var in struct{ CSR string }
		_ = json.Unmarshal(payload, &in)
		der, _ := base64.RawURLEncoding.DecodeString(in.CSR)
		csr, err := x509.ParseCertificateRequest(der)
		if err != nil {
			reply(400, "", obj{"type": "urn:ietf:params:acme:error:badCSR", "detail": err.Error()})
			return
		}
		a.chain = a.root.sign(csr.PublicKey, csr.DNSNames, time.Now().Add(-time.Hour), time.Now().Add(90*24*time.Hour))
		reply(200, "/order/1", order())
	case "/cert":
		w.Header().Set("Replay-Nonce", "last")
		w.Header().Set("Content-Type", "application/pem-certificate-chain")
		_, _ = w.Write(a.chain)
	default:
		reply(404, "", obj{"type": "urn:ietf:params:acme:error:malformed", "detail": r.URL.Path})
	}
}

func (a *acmeServer) validate() error {
	if a.method == "tls-alpn-01" {
		c, err := tls.Dial("tcp", a.httpsAddr, &tls.Config{ServerName: a.host, NextProtos: []string{acmeTLS}, InsecureSkipVerify: true})
		if err != nil {
			return err
		}
		defer c.Close()
		if st := c.ConnectionState(); st.NegotiatedProtocol != acmeTLS || st.PeerCertificates[0].VerifyHostname(a.host) != nil {
			return fmt.Errorf("got %q and %v", st.NegotiatedProtocol, st.PeerCertificates[0].DNSNames)
		}
		return nil
	}
	body, err := getAs(a.httpAddr, a.host, "/.well-known/acme-challenge/our-token")
	if err == nil && !strings.HasPrefix(body, "our-token.") {
		err = fmt.Errorf("got %q", body)
	}
	return err
}

func getAs(addr, host, path string) (string, error) {
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+path, nil)
	req.Host = host
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return string(b), err
}

// The whole way of a certificate with the real ACME client, over loopback.
func TestChallengesAreAnsweredThroughOurListeners(t *testing.T) {
	for _, method := range []string{"http-01", "tls-alpn-01"} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			k := testkit.New(t, nil)
			host := method + ".example.com" // certmagic keeps challenges in a global map
			d := k.Add(func(d *model.Domain) { d.Name = host })

			var m *Manager
			var here atomic.Bool
			edge := httptest.NewUnstartedServer(nil)
			origin := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("origin")) })
			edge.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { m.HTTPChallenge(origin).ServeHTTP(w, r) })
			secure, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer secure.Close()

			a := &acmeServer{root: newRoot(t, "Real CA"), method: method, httpAddr: edge.Listener.Addr().String(), httpsAddr: secure.Addr().String()}
			a.Server = httptest.NewServer(a)
			defer a.Server.Close()
			port := func(l net.Listener) int { return l.Addr().(*net.TCPAddr).Port }
			m, err = newManager(Options{Dir: t.TempDir(), Engine: k.Engine, Log: slog.New(slog.DiscardHandler),
				HostOK: func(int64, string) bool { return here.Load() }}, tuning{retry: []time.Duration{time.Hour},
				newCA: func(cfg *certmagic.Config, _ bool, email string) ca {
					return certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{CA: a.URL + "/dir", Email: email, Agreed: true, Logger: cfg.Logger,
						DisableDistributedSolvers: true, ListenHost: "127.0.0.1", AltHTTPPort: port(edge.Listener), AltTLSALPNPort: port(secure)})
				}})
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			edge.Start()
			defer edge.Close()
			go func() {
				for {
					c, err := secure.Accept()
					if err != nil {
						return
					}
					go func() { _ = tls.Server(c, m.TLSConfig()).HandshakeContext(context.Background()); c.Close() }()
				}
			}()

			here.Store(true) // the listeners are up
			if err := m.Sync(context.Background()); err != nil {
				t.Fatal(err)
			}
			eventually(t, "a certificate or an error", func() bool {
				st := m.Status(&d.Domain, []string{host})[0]
				if st.State == "failed" {
					t.Fatal(st.LastError)
				}
				return st.State == "valid"
			})
			for _, path := range []string{"/.well-known/acme-challenge/our-token", "/.well-known/acme-challenge/theirs"} {
				if body, err := getAs(a.httpAddr, host, path); err != nil || body != "origin" {
					t.Errorf("%s answered %q, %v instead of passing it on", path, body, err)
				}
			}
		})
	}
}
