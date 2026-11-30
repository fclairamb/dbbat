package shared

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/fclairamb/dbbat/internal/crypto"
	"github.com/fclairamb/dbbat/internal/proxy/upstream"
	"github.com/fclairamb/dbbat/internal/store"
)

// These tests pin that a pooled via entry follows edits of the row it was
// built from: an edit (which always bumps updated_at) takes effect on the next
// session, while sessions already open stay on what they dialed.

// bastionRow builds an SSH bastion row pointing at addr.
func bastionRow(t *testing.T, uid uuid.UUID, addr, privateKey string) *store.Server {
	t.Helper()

	host, port := splitHostPort(t, addr)

	return &store.Server{
		UID: uid, Host: host, Port: port,
		Username: "tester", Protocol: store.ProtocolSSH,
		UpdatedAt:    time.Unix(1_700_000_000, 0),
		ProtocolData: &store.ServerProtocolData{SSH: &store.SSHServerData{PrivateKey: privateKey}},
	}
}

func (s *fakeSSHServer) channels() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.dialCount
}

func (d *Dialer) pooledSSH(uid uuid.UUID) *sshEntry {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.clients[uid]
}

func (d *Dialer) pooledTunnel(uid uuid.UUID) *kubeEntry {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.tunnels[uid]
}

func TestPooledBastionFollowsAnEditOfItsRow(t *testing.T) {
	t.Parallel()

	echo := startEchoTarget(t)
	targetHost, targetPort := splitHostPort(t, echo.Addr().String())

	pk, pub := genClientKey(t)
	oldBastion := startFakeSSHServer(t, pub)
	newBastion := startFakeSSHServer(t, pub)

	resolver := newFakeResolver()
	uid := uuid.New()
	resolver.servers[uid] = bastionRow(t, uid, oldBastion.addr(), pk)

	target := &store.Server{
		Host: targetHost, Port: targetPort, Protocol: store.ProtocolPostgreSQL, ViaUID: &uid,
	}

	d := NewDialer()
	ctx := context.Background()

	first, err := d.DialUpstream(ctx, resolver, testKey(), target)
	if err != nil {
		t.Fatalf("first DialUpstream() error = %v", err)
	}
	assertEcho(t, first)

	oldEntry := d.pooledSSH(uid)

	// The admin moves the bastion: new host and port, and the pinned key of
	// the old machine cleared so the new one is learned. UpdateServer always
	// bumps updated_at.
	resolver.mu.Lock()
	edited := bastionRow(t, uid, newBastion.addr(), pk)
	edited.UpdatedAt = edited.UpdatedAt.Add(time.Minute)
	resolver.servers[uid] = edited
	resolver.mu.Unlock()

	second, err := d.DialUpstream(ctx, resolver, testKey(), target)
	if err != nil {
		t.Fatalf("second DialUpstream() error = %v", err)
	}
	defer func() { _ = second.Close() }()
	assertEcho(t, second)

	if got := newBastion.channels(); got != 1 {
		t.Errorf("new bastion channels = %d, want 1: the session after the edit must go through the new bastion", got)
	}
	if got := oldBastion.channels(); got != 1 {
		t.Errorf("old bastion channels = %d, want 1: nothing new may transit the old bastion", got)
	}
	if d.pooledSSH(uid) == oldEntry {
		t.Fatal("the pooled client was not replaced after the row was edited")
	}

	// The session opened before the edit keeps running on the old bastion...
	if oldEntry.isClosed() {
		t.Fatal("the old client was closed under a session still open on it")
	}
	assertEcho(t, first)

	// ...and the old client goes away with its last channel.
	_ = first.Close()
	if !oldEntry.isClosed() {
		t.Error("the retired client was not closed once its last channel ended")
	}
}

func TestPooledBastionIsReusedWhileItsRowIsUnchanged(t *testing.T) {
	t.Parallel()

	echo := startEchoTarget(t)
	targetHost, targetPort := splitHostPort(t, echo.Addr().String())

	pk, pub := genClientKey(t)
	fake := startFakeSSHServer(t, pub)

	resolver := newFakeResolver()
	uid := uuid.New()
	resolver.servers[uid] = bastionRow(t, uid, fake.addr(), pk)

	target := &store.Server{
		Host: targetHost, Port: targetPort, Protocol: store.ProtocolPostgreSQL, ViaUID: &uid,
	}

	d := NewDialer()

	for i := range 2 {
		conn, err := d.DialUpstream(context.Background(), resolver, testKey(), target)
		if err != nil {
			t.Fatalf("DialUpstream() #%d error = %v", i, err)
		}
		assertEcho(t, conn)
		_ = conn.Close()
	}

	// The TOFU pin written on the first connect must not count as an edit.
	entry := d.pooledSSH(uid)
	if entry == nil {
		t.Fatal("no pooled client")
	}

	conn, err := d.DialUpstream(context.Background(), resolver, testKey(), target)
	if err != nil {
		t.Fatalf("DialUpstream() error = %v", err)
	}
	defer func() { _ = conn.Close() }()

	if d.pooledSSH(uid) != entry {
		t.Error("the pooled client was rebuilt although its row did not change")
	}
	if entry.isClosed() {
		t.Error("an unchanged pooled client was closed")
	}
}

// fakeAPIServer is a TLS endpoint that rejects every request with a 401 and
// records the bearer tokens it was sent. onRequest, when set, runs before the
// response is written.
type fakeAPIServer struct {
	srv       *httptest.Server
	mu        sync.Mutex
	tokens    []string
	onRequest func(token string)
}

func startFakeAPIServer(t *testing.T) *fakeAPIServer {
	t.Helper()

	f := &fakeAPIServer{}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")

		f.mu.Lock()
		f.tokens = append(f.tokens, token)
		hook := f.onRequest
		f.mu.Unlock()

		if hook != nil {
			hook(token)
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"Status","status":"Failure","message":"Unauthorized","reason":"Unauthorized","code":401}`))
	}))
	t.Cleanup(f.srv.Close)

	return f
}

func (f *fakeAPIServer) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.tokens...)
}

func (f *fakeAPIServer) caPEM() string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw}))
}

// apiClusterRow builds a cluster row for the fake API server with the given
// token, trusting it by opting out of verification.
func apiClusterRow(t *testing.T, api *fakeAPIServer, uid uuid.UUID, token string) *store.Server {
	t.Helper()

	host, port := splitHostPort(t, strings.TrimPrefix(api.srv.URL, "https://"))

	encrypted, err := crypto.Encrypt([]byte(token), testKey(), crypto.ServerAAD(uid.String()))
	if err != nil {
		t.Fatalf("encrypt token: %v", err)
	}

	return &store.Server{
		UID: uid, Host: host, Port: port,
		Protocol:          store.ProtocolKubernetes,
		PasswordEncrypted: encrypted,
		UpdatedAt:         time.Unix(1_700_000_000, 0),
		ProtocolData: &store.ServerProtocolData{
			Kubernetes: &store.KubernetesServerData{Namespace: "data", InsecureSkipTLSVerify: true},
		},
	}
}

func containsToken(tokens []string, want string) bool {
	for _, tok := range tokens {
		if tok == want {
			return true
		}
	}

	return false
}

func TestPooledTunnelFollowsAnEditOfItsClusterRow(t *testing.T) {
	t.Parallel()

	api := startFakeAPIServer(t)
	resolver := newFakeResolver()
	uid := uuid.New()
	resolver.servers[uid] = apiClusterRow(t, api, uid, "old-token")

	target := &store.Server{Host: "db-0", Port: 5432, Protocol: store.ProtocolPostgreSQL, ViaUID: &uid}

	d := NewDialer()
	ctx := context.Background()

	_, err := d.DialUpstream(ctx, resolver, testKey(), target)
	if !errors.Is(err, upstream.ErrKubernetesUnauthorized) {
		t.Fatalf("first DialUpstream() error = %v, want ErrKubernetesUnauthorized", err)
	}

	oldEntry := d.pooledTunnel(uid)
	if oldEntry == nil {
		t.Fatal("no pooled tunnel after the first dial")
	}

	// A 401 with an unchanged row is permanent: no rebuild.
	_, _ = d.DialUpstream(ctx, resolver, testKey(), target)
	if d.pooledTunnel(uid) != oldEntry {
		t.Fatal("a 401 on an unchanged row rebuilt the tunnel")
	}

	// The admin rotates the token and switches TLS verification on, pinning
	// the API server's CA.
	resolver.mu.Lock()
	edited := apiClusterRow(t, api, uid, "new-token")
	edited.UpdatedAt = edited.UpdatedAt.Add(time.Minute)
	edited.ProtocolData.Kubernetes.InsecureSkipTLSVerify = false
	edited.ProtocolData.Kubernetes.CACert = api.caPEM()
	resolver.servers[uid] = edited
	resolver.mu.Unlock()

	before := len(api.seen())

	_, err = d.DialUpstream(ctx, resolver, testKey(), target)
	if !errors.Is(err, upstream.ErrKubernetesUnauthorized) {
		t.Fatalf("DialUpstream() after the edit error = %v, want ErrKubernetesUnauthorized", err)
	}

	after := api.seen()[before:]
	if len(after) == 0 {
		t.Fatal("the API server saw no request after the edit")
	}
	for _, tok := range after {
		if tok != "new-token" {
			t.Errorf("token sent after the edit = %q, want %q", tok, "new-token")
		}
	}
	if d.pooledTunnel(uid) == oldEntry {
		t.Error("the pooled tunnel was not replaced after the row was edited")
	}
}

func TestPooledTunnelRereadsItsRowOnAnAuthFailure(t *testing.T) {
	t.Parallel()

	api := startFakeAPIServer(t)
	resolver := newFakeResolver()
	uid := uuid.New()
	resolver.servers[uid] = apiClusterRow(t, api, uid, "old-token")

	d := NewDialer()
	ctx := context.Background()

	initial, err := d.ConnectKubernetes(ctx, resolver, testKey(), uid)
	if err != nil {
		t.Fatalf("ConnectKubernetes() error = %v", err)
	}

	// The token is rotated and revoked between the dialer's freshness check
	// and the dial itself: the request carrying the old token is the one that
	// sees the 401, and the row has moved by the time it comes back.
	edited := apiClusterRow(t, api, uid, "new-token")
	edited.UpdatedAt = edited.UpdatedAt.Add(time.Minute)

	var once sync.Once

	api.mu.Lock()
	api.onRequest = func(token string) {
		if token != "old-token" {
			return
		}
		once.Do(func() {
			resolver.mu.Lock()
			resolver.servers[uid] = edited
			resolver.mu.Unlock()
		})
	}
	api.mu.Unlock()

	target := &store.Server{Host: "db-0", Port: 5432, Protocol: store.ProtocolPostgreSQL, ViaUID: &uid}

	_, err = d.DialUpstream(ctx, resolver, testKey(), target)
	if !errors.Is(err, upstream.ErrKubernetesUnauthorized) {
		t.Fatalf("DialUpstream() error = %v, want ErrKubernetesUnauthorized", err)
	}

	seen := api.seen()
	if !containsToken(seen, "old-token") || !containsToken(seen, "new-token") {
		t.Fatalf("tokens seen = %v, want the old one then one rebuild with the new one", seen)
	}
	if last := seen[len(seen)-1]; last != "new-token" {
		t.Errorf("last token = %q, want %q", last, "new-token")
	}

	pooled := d.pooledTunnel(uid)
	if pooled == nil || pooled.tunnel == initial {
		t.Error("the tunnel was not rebuilt from the edited row")
	}

	// Exactly one rebuild: the new token's 401 is final.
	newCount := 0
	for _, tok := range seen {
		if tok == "new-token" {
			newCount++
		}
	}
	oldCount := len(seen) - newCount
	if newCount != oldCount {
		t.Errorf("requests with the new token = %d, with the old = %d: want one rebuilt attempt mirroring the first", newCount, oldCount)
	}
}
