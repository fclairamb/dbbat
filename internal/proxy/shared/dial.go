package shared

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/fclairamb/dbbat/internal/proxy/upstream"
	"github.com/fclairamb/dbbat/internal/store"
)

// dialTimeout bounds both the plain TCP dial and the SSH handshake.
const dialTimeout = 30 * time.Second

// ErrSSHHostKeyMismatch is returned when a bastion presents a host key that
// differs from the TOFU-pinned one recorded on first connect.
var ErrSSHHostKeyMismatch = errors.New("ssh: host key mismatch with pinned known_host_key")

// ErrBastionNotSSH is returned when a via_uid resolves to a non-ssh row.
var ErrBastionNotSSH = errors.New("ssh: via_uid does not reference an ssh server")

// ErrViaNotTunnel is returned when a via_uid resolves to a row that is neither
// an SSH bastion nor a Kubernetes cluster — i.e. not a dial path at all.
var ErrViaNotTunnel = errors.New("via_uid does not reference a tunnel server (ssh or kubernetes)")

// ErrKubernetesViaUnsupported is returned when an SSH bastion is itself placed
// behind a Kubernetes tunnel. The reverse (a cluster reached through a bastion)
// is supported; this direction would need a relay and is deliberately deferred.
var ErrKubernetesViaUnsupported = errors.New("kubernetes: an ssh bastion cannot be reached through a kubernetes tunnel")

// ErrNoSSHAuthMethod is returned when a bastion row has neither a private key
// nor a password to authenticate with.
var ErrNoSSHAuthMethod = errors.New("ssh: bastion has no usable auth method (private key or password)")

// ServerResolver resolves server rows and persists TOFU pins — an SSH
// bastion's host key, a Kubernetes API server's CA bundle. Satisfied by
// *store.Store; an interface so the dialer can be unit-tested with a fake.
type ServerResolver interface {
	GetServerByUID(ctx context.Context, uid uuid.UUID) (*store.Server, error)
	SetKnownHostKey(ctx context.Context, uid uuid.UUID, hostKey string) error
	SetKubernetesCACert(ctx context.Context, uid uuid.UUID, caCert string) error
}

// Dialer opens upstream connections, tunneling through a *via* row when a
// server row's ViaUID is set. Two kinds of via row exist and are pooled the
// same way, keyed by server UID: an SSH bastion yields a shared *ssh.Client
// carrying one channel per session, and a Kubernetes cluster yields a shared
// port-forward tunnel carrying one stream pair per session. A dead entry of
// either kind is transparently rebuilt.
//
// A pooled entry also follows edits of the rows it was built from: each dial
// re-reads them and rebuilds the entry when one's updated_at moved (see
// viaDeps). A replaced SSH client is not closed under the sessions riding it:
// it is closed when its last channel ends.
type Dialer struct {
	mu      sync.Mutex
	clients map[uuid.UUID]*sshEntry
	tunnels map[uuid.UUID]*kubeEntry
}

// NewDialer builds an empty Dialer with its own via pools.
func NewDialer() *Dialer {
	return &Dialer{
		clients: make(map[uuid.UUID]*sshEntry),
		tunnels: make(map[uuid.UUID]*kubeEntry),
	}
}

// defaultDialer is the process-wide pool shared by all four proxies.
var defaultDialer = NewDialer()

// DialUpstream dials srv's host:port using the process-wide pooled dialer.
// resolver loads the via chain and persists TOFU host keys; encryptionKey
// decrypts bastion SSH secrets.
func DialUpstream(ctx context.Context, resolver ServerResolver, encryptionKey []byte, srv *store.Server) (net.Conn, error) {
	return defaultDialer.DialUpstream(ctx, resolver, encryptionKey, srv)
}

// DialUpstream dials srv's host:port directly, or through srv.ViaUID's via
// chain when set — an SSH bastion (recursing for multi-hop jump hosts) or a
// Kubernetes cluster.
func (d *Dialer) DialUpstream(ctx context.Context, resolver ServerResolver, encryptionKey []byte, srv *store.Server) (net.Conn, error) {
	if srv.ViaUID == nil {
		addr := net.JoinHostPort(srv.Host, strconv.Itoa(srv.Port))

		var nd net.Dialer
		nd.Timeout = dialTimeout
		conn, err := nd.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("failed to dial upstream %s: %w", addr, err)
		}
		return conn, nil
	}

	via, err := resolver.GetServerByUID(ctx, *srv.ViaUID)
	if err != nil {
		return nil, fmt.Errorf("failed to load via server: %w", err)
	}

	if via.Protocol == store.ProtocolKubernetes {
		return d.dialViaKubernetes(ctx, resolver, encryptionKey, srv, via)
	}

	return d.dialViaSSH(ctx, resolver, encryptionKey, srv, via)
}

// dialViaSSH opens a direct-tcpip channel to the target through a pooled
// bastion client, dropping and rebuilding the client once if it turns out to be
// stale (the bastion silently dropped the pooled connection).
func (d *Dialer) dialViaSSH(
	ctx context.Context,
	resolver ServerResolver,
	encryptionKey []byte,
	srv *store.Server,
	via *store.Server,
) (net.Conn, error) {
	addr := net.JoinHostPort(srv.Host, strconv.Itoa(srv.Port))

	entry, err := d.sshEntryFor(ctx, resolver, encryptionKey, via.UID, nil, via)
	if err != nil {
		return nil, err
	}

	conn, err := entry.dial(ctx, "tcp", addr)
	if err != nil {
		// The pooled client may be stale (bastion dropped the connection).
		// Retire it (sessions still on it keep running) and retry once with a
		// fresh client.
		d.retireSSH(via.UID, entry)
		entry, err = d.sshEntryFor(ctx, resolver, encryptionKey, via.UID, nil, nil)
		if err != nil {
			return nil, err
		}
		conn, err = entry.dial(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("failed to dial %s through ssh bastion: %w", addr, err)
		}
	}
	return conn, nil
}

// dialViaKubernetes opens a port-forward stream to the target through a pooled
// cluster tunnel.
//
// The target's Host is a pod name or `svc/<name>` in the tunnel's namespace,
// and its Port is the *container* port. Note what this does not do: unlike an
// SSH direct-tcpip channel, a port-forward reaches a pod's own port and nothing
// else, so a database merely routable from the cluster network is out of reach.
//
// The retry mirrors the SSH path but earns its keep differently: there is no
// shared stream connection to go stale here (each session upgrades its own),
// so what the retry buys is a **re-resolution** of svc→pod against a freshly
// built client. Pods move; a name that resolved a minute ago may name a pod
// that has since been rescheduled.
func (d *Dialer) dialViaKubernetes(
	ctx context.Context,
	resolver ServerResolver,
	encryptionKey []byte,
	srv *store.Server,
	via *store.Server,
) (net.Conn, error) {
	viaUID := via.UID

	entry, err := d.kubernetesEntryFor(ctx, resolver, encryptionKey, viaUID, via)
	if err != nil {
		return nil, err
	}

	conn, err := entry.tunnel.Dial(ctx, srv.Host, srv.Port)
	if err == nil {
		return conn, nil
	}

	// A permanent failure — a dead token, a missing RBAC verb, a pod name that
	// does not exist — fails identically on the second attempt. Retrying it
	// would only double the API calls and evict a perfectly good pooled tunnel
	// every time someone typos a host.
	//
	// The one exception is a failure the row itself can fix (a rejected token,
	// a refused verb, a CA that no longer verifies) when the row has been
	// edited since the tunnel was built — a token rotated *and* revoked in
	// between the freshness check and this dial. The row is re-read once, and
	// the tunnel rebuilt only if it moved, so this cannot loop.
	if upstream.IsPermanentError(err) {
		if isRowDependentFailure(err) {
			current, checkErr := depsCurrent(ctx, resolver, entry.deps, nil)
			if checkErr == nil && !current {
				d.forgetTunnel(viaUID, entry)

				return d.redialViaKubernetes(ctx, resolver, encryptionKey, srv, viaUID)
			}
		}

		return nil, fmt.Errorf("failed to reach %s:%d through the kubernetes tunnel: %w",
			srv.Host, srv.Port, err)
	}

	d.forgetTunnel(viaUID, entry)

	return d.redialViaKubernetes(ctx, resolver, encryptionKey, srv, viaUID)
}

// redialViaKubernetes is the single retry of dialViaKubernetes, against a
// freshly built tunnel.
func (d *Dialer) redialViaKubernetes(
	ctx context.Context,
	resolver ServerResolver,
	encryptionKey []byte,
	srv *store.Server,
	viaUID uuid.UUID,
) (net.Conn, error) {
	entry, err := d.kubernetesEntryFor(ctx, resolver, encryptionKey, viaUID, nil)
	if err != nil {
		return nil, err
	}

	conn, err := entry.tunnel.Dial(ctx, srv.Host, srv.Port)
	if err != nil {
		return nil, fmt.Errorf("failed to reach %s:%d through the kubernetes tunnel: %w",
			srv.Host, srv.Port, err)
	}

	return conn, nil
}

// kubernetesEntryFor returns a pooled (or freshly built) tunnel for the
// cluster row identified by uid. A pooled tunnel whose cluster row (or bastion
// chain) was edited since it was built is replaced. row, when non-nil, is the
// cluster row the caller has just read.
//
// The cluster row may itself carry a via_uid pointing at an SSH bastion, in
// which case every TCP connection to the API server is dialed through it. The
// reverse nesting is refused rather than silently mis-dialed.
func (d *Dialer) kubernetesEntryFor(
	ctx context.Context,
	resolver ServerResolver,
	encryptionKey []byte,
	uid uuid.UUID,
	row *store.Server,
) (*kubeEntry, error) {
	d.mu.Lock()
	pooled, ok := d.tunnels[uid]
	d.mu.Unlock()

	if ok {
		current, err := depsCurrent(ctx, resolver, pooled.deps, row)
		if err != nil {
			return nil, err
		}
		if current {
			return pooled, nil
		}

		d.forgetTunnel(uid, pooled)
	}

	cluster := row
	if cluster == nil || cluster.UID != uid {
		var err error

		cluster, err = resolver.GetServerByUID(ctx, uid)
		if err != nil {
			return nil, fmt.Errorf("failed to load kubernetes cluster: %w", err)
		}
	}
	if cluster.Protocol != store.ProtocolKubernetes {
		return nil, fmt.Errorf("%w: %s", ErrViaNotTunnel, uid)
	}

	// Work on a copy: decryption writes the plaintext token into the row, and
	// the caller's row must stay as it was read.
	cp := *cluster
	cluster = &cp

	// The ServiceAccount token rides in the row's encrypted password column, so
	// it travels the same AAD-bound path as a database password.
	if len(cluster.PasswordEncrypted) > 0 {
		if err := cluster.DecryptPassword(encryptionKey); err != nil {
			return nil, err
		}
	}

	cfg := upstream.KubernetesConfig{
		Host:      cluster.Host,
		Port:      cluster.Port,
		Token:     cluster.Password,
		Namespace: cluster.KubernetesNamespaceOrDefault(),
		UserAgent: kubernetesUserAgent,
	}

	if kd := cluster.KubernetesData(); kd != nil {
		cfg.CACert = kd.CACert
		cfg.LearnedCACert = kd.LearnedCACert
		cfg.InsecureSkipTLSVerify = kd.InsecureSkipTLSVerify
	}

	deps := viaDeps{}.with(uid, cluster.UpdatedAt)

	if cluster.ViaUID != nil {
		bastion, err := d.sshEntryFor(ctx, resolver, encryptionKey, *cluster.ViaUID, nil, nil)
		if err != nil {
			return nil, err
		}
		for k, v := range bastion.deps {
			deps = deps.with(k, v)
		}
		cfg.DialContext = bastion.dial
	}

	// The constructor is the single source of truth for "this row configures no
	// trust", so it is asked first and the TOFU capture happens only when it
	// says so. That ordering also means a row missing its token or its host is
	// rejected before anything is dialed.
	tunnel, err := upstream.NewKubernetesTunnel(cfg)
	if errors.Is(err, upstream.ErrKubernetesNoCACert) {
		if learnErr := learnKubernetesCACert(ctx, resolver, uid, &cfg); learnErr != nil {
			return nil, learnErr
		}

		tunnel, err = upstream.NewKubernetesTunnel(cfg)
	}

	if err != nil {
		return nil, err
	}

	entry := &kubeEntry{tunnel: tunnel, deps: deps}

	d.mu.Lock()
	// Another goroutine may have won the race with a tunnel built from the same
	// rows; keep whichever is already pooled so concurrent sessions share one
	// client. One built from other rows is replaced.
	if existing, ok := d.tunnels[uid]; ok && sameDeps(existing.deps, deps) {
		d.mu.Unlock()
		return existing, nil
	}
	d.tunnels[uid] = entry
	d.mu.Unlock()

	return entry, nil
}

// sameDeps reports whether two entries were built from the same row versions.
func sameDeps(a, b viaDeps) bool {
	if len(a) != len(b) {
		return false
	}

	for k, v := range a {
		if w, ok := b[k]; !ok || !w.Equal(v) {
			return false
		}
	}

	return true
}

// kubernetesUserAgent identifies dbbat in the cluster audit log, which is a
// large part of why riding the API server is worth it in the first place.
const kubernetesUserAgent = "dbbat/port-forward"

// learnKubernetesCACert performs the TOFU pin, and is called only when
// NewKubernetesTunnel has already reported that the row configures no trust —
// i.e. it supplied no CA bundle, learned none yet, and did not opt out of
// verification. An operator-supplied bundle always wins, an explicit insecure
// opt-out is honored, and an existing learned pin is what later connects are
// verified against; in all three cases this is never reached.
//
// Failing to *persist* the pin is fatal here, unlike the SSH path, which pins
// after a usable connection already exists and so downgrades the failure to a
// warning. Nothing is connected yet at this point, and a pin that is not
// recorded means the next connect learns afresh from whatever is presented
// then — TOFU in name only. Better to refuse than to look pinned.
func learnKubernetesCACert(
	ctx context.Context,
	resolver ServerResolver,
	uid uuid.UUID,
	cfg *upstream.KubernetesConfig,
) error {
	learned, err := upstream.LearnKubernetesCACert(ctx, *cfg)
	if err != nil {
		return err
	}

	if err := resolver.SetKubernetesCACert(ctx, uid, learned); err != nil {
		return fmt.Errorf("kubernetes tunnel: learned the API server CA but failed to pin it: %w", err)
	}

	cfg.LearnedCACert = learned

	return nil
}

// ConnectBastion dials (or reuses a pooled connection to) the SSH bastion row
// identified by uid, completing the handshake and — on first connect — pinning
// the presented host key via resolver.SetKnownHostKey.
//
// It exists so a connectivity check can validate a `protocol: ssh` row on its
// own, with no database target behind it. Callers that want to force a real
// dial (rather than reuse a pooled client) must use a fresh Dialer.
func (d *Dialer) ConnectBastion(
	ctx context.Context,
	resolver ServerResolver,
	encryptionKey []byte,
	uid uuid.UUID,
) (*ssh.Client, error) {
	entry, err := d.sshEntryFor(ctx, resolver, encryptionKey, uid, nil, nil)
	if entry == nil {
		return nil, err
	}

	return entry.client, err
}

// ConnectKubernetes returns a pooled (or freshly built) tunnel for the
// Kubernetes cluster row identified by uid.
//
// It exists so a connectivity check can validate a `protocol: kubernetes` row
// on its own, with no database target behind it — the counterpart of
// ConnectBastion. Building the tunnel does no I/O; the caller is what probes.
func (d *Dialer) ConnectKubernetes(
	ctx context.Context,
	resolver ServerResolver,
	encryptionKey []byte,
	uid uuid.UUID,
) (*upstream.KubernetesTunnel, error) {
	entry, err := d.kubernetesEntryFor(ctx, resolver, encryptionKey, uid, nil)
	if err != nil {
		return nil, err
	}

	return entry.tunnel, nil
}

// Close tears down every pooled via entry. Used by short-lived dialers
// (connectivity checks) so a probe does not leak an SSH connection.
func (d *Dialer) Close() {
	d.mu.Lock()
	for uid, e := range d.clients {
		e.closeNow()
		delete(d.clients, uid)
	}
	// Kubernetes tunnels hold no socket of their own: the upgraded connection
	// is created per DialPod and owned by the returned conn, so forgetting the
	// tunnel is all the teardown there is.
	for uid := range d.tunnels {
		delete(d.tunnels, uid)
	}
	d.mu.Unlock()
}

// drop removes a (presumed dead) via entry from the pool. An SSH client is
// retired rather than closed outright, so sessions still on it end on their
// own terms.
func (d *Dialer) drop(uid uuid.UUID) {
	d.mu.Lock()
	e, ok := d.clients[uid]
	delete(d.clients, uid)
	delete(d.tunnels, uid)
	d.mu.Unlock()

	if ok {
		e.retire()
	}
}

// sshEntryFor returns a pooled (or freshly dialed) SSH client for the bastion
// identified by uid. A pooled client whose bastion row (or any hop of its jump
// chain) was edited since it was dialed is retired and replaced. row, when
// non-nil, is the bastion row the caller has just read. seen guards against
// via_uid cycles during multi-hop resolution (the store validates this too,
// but the dialer must not loop).
//
// When the handshake succeeds but the TOFU pin cannot be persisted, the pooled
// entry is returned together with the error.
func (d *Dialer) sshEntryFor(
	ctx context.Context,
	resolver ServerResolver,
	encryptionKey []byte,
	uid uuid.UUID,
	seen map[uuid.UUID]bool,
	row *store.Server,
) (*sshEntry, error) {
	if pooled, ok, err := d.currentSSHEntry(ctx, resolver, uid, row); ok || err != nil {
		return pooled, err
	}

	if seen == nil {
		seen = make(map[uuid.UUID]bool)
	}
	if seen[uid] {
		return nil, ErrServerViaCycleDial
	}
	seen[uid] = true

	bastion := row
	if bastion == nil || bastion.UID != uid {
		var err error

		bastion, err = resolver.GetServerByUID(ctx, uid)
		if err != nil {
			return nil, fmt.Errorf("failed to load ssh bastion: %w", err)
		}
	}
	if bastion.Protocol == store.ProtocolKubernetes {
		// The store lets this chain validate; the dialer is what has not grown
		// support for it. Say so precisely rather than "not an ssh server".
		return nil, fmt.Errorf("%w: %s", ErrKubernetesViaUnsupported, uid)
	}
	if bastion.Protocol != store.ProtocolSSH {
		return nil, fmt.Errorf("%w: %s", ErrBastionNotSSH, uid)
	}

	bastion, err := decryptedBastion(bastion, encryptionKey)
	if err != nil {
		return nil, err
	}

	auths, err := sshAuthMethods(bastion)
	if err != nil {
		return nil, err
	}

	var recordedKey string
	cfg := &ssh.ClientConfig{
		User:            bastion.Username,
		Auth:            auths,
		HostKeyCallback: hostKeyCallback(bastion, &recordedKey),
		Timeout:         dialTimeout,
	}

	bastionAddr := net.JoinHostPort(bastion.Host, strconv.Itoa(bastion.Port))
	deps := viaDeps{}.with(uid, bastion.UpdatedAt)

	rawConn, deps, err := d.bastionRawConn(ctx, resolver, encryptionKey, bastion, seen, deps)
	if err != nil {
		return nil, err
	}

	// ssh.NewClientConn has no context parameter, so a bastion that accepts the
	// TCP connection and then goes silent would block for cfg.Timeout regardless
	// of the caller's deadline. Project the context deadline onto the raw
	// connection for the duration of the handshake, then clear it — the pooled
	// client must not inherit a deadline.
	if deadline, ok := ctx.Deadline(); ok {
		_ = rawConn.SetDeadline(deadline)
	}

	sshConn, chans, reqs, err := ssh.NewClientConn(rawConn, bastionAddr, cfg)
	if err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("ssh handshake with %s failed: %w", bastionAddr, err)
	}

	_ = rawConn.SetDeadline(time.Time{})

	entry := &sshEntry{client: ssh.NewClient(sshConn, chans, reqs), deps: deps}

	// TOFU: persist the host key learned on first connect.
	if recordedKey != "" && (bastion.SSHData() == nil || bastion.SSHData().KnownHostKey == "") {
		if err := resolver.SetKnownHostKey(ctx, uid, recordedKey); err != nil {
			// Non-fatal: the connection works, we just failed to pin. Surface
			// via error so the caller can log, but keep the client usable by
			// pooling it first.
			d.pool(uid, entry)
			return entry, fmt.Errorf("connected but failed to pin ssh host key: %w", err)
		}
	}

	d.pool(uid, entry)
	return entry, nil
}

// decryptedBastion returns a copy of the bastion row with its SSH secrets and
// password decrypted. It works on a copy because decryption writes plaintext
// into the row, and the caller's row must stay as it was read.
func decryptedBastion(row *store.Server, encryptionKey []byte) (*store.Server, error) {
	bastion := *row
	if row.ProtocolData != nil {
		pd := *row.ProtocolData
		if pd.SSH != nil {
			sd := *pd.SSH
			pd.SSH = &sd
		}
		bastion.ProtocolData = &pd
	}

	if err := bastion.DecryptSSHSecrets(encryptionKey); err != nil {
		return nil, err
	}
	// A bastion may authenticate by key only; decrypt the password just for the
	// password-auth path (an empty/absent ciphertext means no password auth).
	if len(bastion.PasswordEncrypted) > 0 {
		if err := bastion.DecryptPassword(encryptionKey); err != nil {
			return nil, err
		}
	}

	return &bastion, nil
}

// bastionRawConn obtains the raw connection to the bastion: direct, or through
// its own upstream bastion (multi-hop jump chain), in which case the parent's
// row versions are added to deps. Through a parent, the raw connection is a
// channel counted on the parent's entry, so a retired parent stays up as long
// as this client does.
func (d *Dialer) bastionRawConn(
	ctx context.Context,
	resolver ServerResolver,
	encryptionKey []byte,
	bastion *store.Server,
	seen map[uuid.UUID]bool,
	deps viaDeps,
) (net.Conn, viaDeps, error) {
	bastionAddr := net.JoinHostPort(bastion.Host, strconv.Itoa(bastion.Port))

	var (
		rawConn net.Conn
		err     error
	)

	if bastion.ViaUID == nil {
		var nd net.Dialer
		nd.Timeout = dialTimeout
		rawConn, err = nd.DialContext(ctx, "tcp", bastionAddr)
	} else {
		parent, parentErr := d.sshEntryFor(ctx, resolver, encryptionKey, *bastion.ViaUID, seen, nil)
		if parentErr != nil {
			return nil, nil, parentErr
		}
		for k, v := range parent.deps {
			deps = deps.with(k, v)
		}
		rawConn, err = parent.dial(ctx, "tcp", bastionAddr)
	}

	if err != nil {
		return nil, nil, fmt.Errorf("failed to reach ssh bastion %s: %w", bastionAddr, err)
	}

	return rawConn, deps, nil
}

// currentSSHEntry returns the pooled client for uid when it was built from the
// current version of its rows, retiring it when one of them was edited. ok is
// false when there is nothing usable in the pool.
func (d *Dialer) currentSSHEntry(
	ctx context.Context,
	resolver ServerResolver,
	uid uuid.UUID,
	row *store.Server,
) (*sshEntry, bool, error) {
	d.mu.Lock()
	pooled, ok := d.clients[uid]
	d.mu.Unlock()

	if !ok {
		return nil, false, nil
	}

	current, err := depsCurrent(ctx, resolver, pooled.deps, row)
	if err != nil {
		return nil, false, err
	}
	if current && !pooled.isClosed() {
		return pooled, true, nil
	}

	d.retireSSH(uid, pooled)

	return nil, false, nil
}

// pool stores entry under uid, retiring any entry it displaces.
func (d *Dialer) pool(uid uuid.UUID, entry *sshEntry) {
	d.mu.Lock()
	existing, ok := d.clients[uid]
	d.clients[uid] = entry
	d.mu.Unlock()

	if ok && existing != entry {
		existing.retire()
	}
}

// ErrServerViaCycleDial mirrors store.ErrServerViaCycle for the dial path.
var ErrServerViaCycleDial = errors.New("ssh: via_uid chain forms a cycle")

// sshAuthMethods builds the SSH auth methods from the bastion's decrypted
// secrets: public-key (with optional passphrase) and/or password.
func sshAuthMethods(bastion *store.Server) ([]ssh.AuthMethod, error) {
	var methods []ssh.AuthMethod

	if sd := bastion.SSHData(); sd != nil && sd.PrivateKey != "" {
		var signer ssh.Signer
		var err error
		if sd.Passphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase([]byte(sd.PrivateKey), []byte(sd.Passphrase))
		} else {
			signer, err = ssh.ParsePrivateKey([]byte(sd.PrivateKey))
		}
		if err != nil {
			return nil, fmt.Errorf("failed to parse ssh private key: %w", err)
		}
		methods = append(methods, ssh.PublicKeys(signer))
	}

	if bastion.Password != "" {
		methods = append(methods, ssh.Password(bastion.Password))
	}

	if len(methods) == 0 {
		return nil, ErrNoSSHAuthMethod
	}
	return methods, nil
}

// hostKeyCallback implements TOFU host-key verification. On first connect
// (no pinned key) it records the presented key into *recorded (persisted by the
// caller) and accepts. On subsequent connects it rejects any key that does not
// match the pinned known_host_key.
func hostKeyCallback(bastion *store.Server, recorded *string) ssh.HostKeyCallback {
	return func(_ string, _ net.Addr, key ssh.PublicKey) error {
		presented := string(ssh.MarshalAuthorizedKey(key))
		presented = trimTrailingNewline(presented)

		var pinned string
		if sd := bastion.SSHData(); sd != nil {
			pinned = sd.KnownHostKey
		}

		if pinned == "" {
			*recorded = presented
			return nil
		}
		if pinned != presented {
			return ErrSSHHostKeyMismatch
		}
		return nil
	}
}

// trimTrailingNewline removes a single trailing '\n' that
// ssh.MarshalAuthorizedKey appends, so pinned/presented comparison is stable.
func trimTrailingNewline(s string) string {
	if len(s) > 0 && s[len(s)-1] == '\n' {
		return s[:len(s)-1]
	}
	return s
}
