package shared

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/fclairamb/dbbat/internal/proxy/upstream"
	"github.com/fclairamb/dbbat/internal/store"
)

// errPooledClientRetired is returned when a channel is requested from a pooled
// SSH client that has already been retired and closed. The callers treat it
// like any other stale-client failure: drop and rebuild once.
var errPooledClientRetired = errors.New("ssh: pooled bastion client was retired")

// viaDeps records, for every via row a pooled entry was built from (the row
// itself plus each hop it was dialed through), the updated_at it had then.
//
// It is what makes the pool follow edits: every dial re-reads those rows and
// rebuilds the entry when one of them moved. Keying on the row rather than on
// an in-process signal is deliberate: an edit made through another replica's
// API is seen the same way, with no signalling between replicas. TOFU pin
// writes (SetKnownHostKey, SetKubernetesCACert) do not touch updated_at, so a
// pin recorded on first connect does not itself trigger a rebuild.
type viaDeps map[uuid.UUID]time.Time

// with returns a copy of deps with uid recorded at updatedAt.
func (deps viaDeps) with(uid uuid.UUID, updatedAt time.Time) viaDeps {
	out := make(viaDeps, len(deps)+1)
	for k, v := range deps {
		out[k] = v
	}

	out[uid] = updatedAt

	return out
}

// depsCurrent reports whether every row in deps still carries the updated_at
// it was recorded with. known, when non-nil, is a row the caller has just read
// and is used instead of a second read of the same uid. A row that can no
// longer be read (deleted, store down) is an error: the dial fails rather than
// riding a tunnel whose configuration can no longer be checked.
func depsCurrent(ctx context.Context, resolver ServerResolver, deps viaDeps, known *store.Server) (bool, error) {
	for uid, updatedAt := range deps {
		row := known
		if row == nil || row.UID != uid {
			var err error

			row, err = resolver.GetServerByUID(ctx, uid)
			if err != nil {
				return false, fmt.Errorf("failed to load via server: %w", err)
			}
		}

		if !row.UpdatedAt.Equal(updatedAt) {
			return false, nil
		}
	}

	return true, nil
}

// sshEntry is a pooled bastion client, with the channels opened on it counted
// so that a retired client is closed only once its last channel has ended:
// sessions already open stay on the upstream they dialed.
type sshEntry struct {
	client *ssh.Client
	deps   viaDeps

	mu      sync.Mutex
	open    int
	retired bool
	closed  bool
}

// dial opens a direct-tcpip channel through the client, counting it until the
// returned connection is closed.
func (e *sshEntry) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()

		return nil, errPooledClientRetired
	}
	e.open++
	e.mu.Unlock()

	conn, err := e.client.DialContext(ctx, network, addr)
	if err != nil {
		e.release()

		return nil, err
	}

	return &trackedConn{Conn: conn, release: e.release}, nil
}

// release accounts for one channel ending, closing a retired client when it
// was the last.
func (e *sshEntry) release() {
	e.mu.Lock()
	e.open--
	closeNow := e.retired && e.open <= 0 && !e.closed
	if closeNow {
		e.closed = true
	}
	e.mu.Unlock()

	if closeNow {
		_ = e.client.Close()
	}
}

// retire marks the entry as no longer pooled: it is closed right away when
// idle, otherwise when its last open channel ends.
func (e *sshEntry) retire() {
	e.mu.Lock()
	e.retired = true
	closeNow := e.open <= 0 && !e.closed
	if closeNow {
		e.closed = true
	}
	e.mu.Unlock()

	if closeNow {
		_ = e.client.Close()
	}
}

// closeNow tears the client down regardless of open channels (Dialer.Close).
func (e *sshEntry) closeNow() {
	e.mu.Lock()
	e.retired = true
	already := e.closed
	e.closed = true
	e.mu.Unlock()

	if !already {
		_ = e.client.Close()
	}
}

// isClosed reports whether the underlying client has been closed.
func (e *sshEntry) isClosed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.closed
}

// trackedConn releases its channel slot on the pooled client exactly once.
type trackedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

// Close closes the channel and releases its slot on the pooled client.
func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)

	return err
}

// kubeEntry is a pooled Kubernetes tunnel. A tunnel owns no socket (each
// session upgrades its own connection), so retiring one is just forgetting it:
// streams already open keep running on their own connections.
type kubeEntry struct {
	tunnel *upstream.KubernetesTunnel
	deps   viaDeps
}

// retireSSH removes e from the pool if it is still the pooled entry for uid,
// and retires it.
func (d *Dialer) retireSSH(uid uuid.UUID, e *sshEntry) {
	d.mu.Lock()
	if cur, ok := d.clients[uid]; ok && cur == e {
		delete(d.clients, uid)
	}
	d.mu.Unlock()

	e.retire()
}

// forgetTunnel removes e from the pool if it is still the pooled entry for uid.
func (d *Dialer) forgetTunnel(uid uuid.UUID, e *kubeEntry) {
	d.mu.Lock()
	if cur, ok := d.tunnels[uid]; ok && cur == e {
		delete(d.tunnels, uid)
	}
	d.mu.Unlock()
}

// isRowDependentFailure reports whether a permanent Kubernetes failure is one
// an edit of the cluster row can fix: a rejected token, a missing RBAC verb,
// or a CA that no longer verifies.
func isRowDependentFailure(err error) bool {
	return errors.Is(err, upstream.ErrKubernetesUnauthorized) ||
		errors.Is(err, upstream.ErrKubernetesForbidden) ||
		errors.Is(err, upstream.ErrKubernetesCAPinMismatch)
}
