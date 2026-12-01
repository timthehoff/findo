// Package smbclient wraps a long-lived SMB2 session to a single NAS share,
// exposing directory listing and file-open operations used by the crawler
// and HTTP handlers.
package smbclient

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hirochachacha/go-smb2"
)

// walkConcurrency bounds how many directory listings run at once during a
// Walk. SMB2 multiplexes many outstanding requests over one connection
// (the negotiated default credit balance is 128), so this doesn't need its
// own connection pool — just a bounded goroutine pool sharing the one
// long-lived session.
const walkConcurrency = 16

// File is an open remote file: sequential and random-access reads, seekable
// (for HTTP Range), and closable. *smb2.File satisfies it; the interface lets
// tests serve in-memory bytes.
type File interface {
	io.Reader
	io.Seeker
	io.ReaderAt
	io.Closer
}

// Client holds a single reused SMB session + mounted share. SMB session
// setup is expensive, so callers should keep one Client alive for the life
// of the process rather than reconnecting per request.
type Client struct {
	host  string
	share string
	user  string
	pass  string

	mu   sync.Mutex
	conn net.Conn
	sess *smb2.Session
	fs   *smb2.Share
}

func New(host, share, user, pass string) *Client {
	return &Client{host: host, share: share, user: user, pass: pass}
}

// splitHost returns the bare hostname (for the UNC share path) and the TCP
// address to dial. A volume's host may carry a port ("localhost:1445") for
// servers not on the standard 445, such as the dev Samba container, where
// the Mac's own file sharing already owns 445.
func splitHost(host string) (hostname, addr string) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h, host
	}
	return host, net.JoinHostPort(host, "445")
}

// ConnectTimeout bounds one attempt to connect, from TCP dial to mounted share.
// It's a variable so tests can shorten it.
var ConnectTimeout = 8 * time.Second

// dial opens a fresh TCP connection, SMB2 session, and mounted share.
// Factored out of connectLocked so Watch can open its own dedicated
// session (a CHANGE_NOTIFY request sits outstanding until an event
// arrives, so it can't share a session with request/response traffic that
// expects a timely reply) without duplicating the setup/error-cleanup
// dance.
func dial(host, share, user, pass string) (net.Conn, *smb2.Session, *smb2.Share, error) {
	hostname, addr := splitHost(host)
	start := time.Now()
	conn, err := net.DialTimeout("tcp", addr, ConnectTimeout)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	// A server that accepts the connection and then says nothing would
	// otherwise hold this call (and a request waiting on it) forever. The
	// deadline covers the whole setup and is lifted once the share is mounted.
	_ = conn.SetDeadline(start.Add(ConnectTimeout))

	d := &smb2.Dialer{
		Initiator: &smb2.NTLMInitiator{
			User:     user,
			Password: pass,
		},
	}

	sess, err := d.Dial(conn)
	if err != nil {
		conn.Close()
		return nil, nil, nil, fmt.Errorf("smb session setup: %w", err)
	}

	fs, err := sess.Mount(fmt.Sprintf(`\\%s\%s`, hostname, share))
	if err != nil {
		sess.Logoff()
		conn.Close()
		return nil, nil, nil, fmt.Errorf("mount share %q: %w", share, err)
	}

	_ = conn.SetDeadline(time.Time{})
	return conn, sess, fs, nil
}

// dialFunc is dial, swappable so tests can exercise reconnect without a server.
var dialFunc = dial

// Connect dials the NAS and mounts the configured share. Safe to call again
// after Close to reconnect.
func (c *Client) Connect() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connectLocked()
}

func (c *Client) connectLocked() error {
	conn, sess, fs, err := dial(c.host, c.share, c.user, c.pass)
	if err != nil {
		return err
	}

	c.conn = conn
	c.sess = sess
	c.fs = fs
	return nil
}

// Close tears down the session. Safe to call on a never-connected Client.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
}

func (c *Client) closeLocked() {
	if c.fs != nil {
		c.fs.Umount()
		c.fs = nil
	}
	if c.sess != nil {
		c.sess.Logoff()
		c.sess = nil
	}
	if c.conn != nil {
		c.conn.Close()
		c.conn = nil
	}
}

// do runs op against the mounted share. If op fails because the session is
// dead it redials once and retries. A failed redial keeps the old handle so
// the next call tries again.
func (c *Client) do(op func(fs *smb2.Share) error) error {
	c.mu.Lock()
	fs := c.fs
	c.mu.Unlock()
	if fs == nil {
		return fmt.Errorf("not connected")
	}

	err := op(fs)
	if err == nil || !sessionLost(fs, err) {
		return err
	}

	fs, rerr := c.reconnect(fs)
	if rerr != nil {
		return fmt.Errorf("%w (reconnect failed: %v)", err, rerr)
	}
	return op(fs)
}

// NTSTATUS codes a server answers with once it has dropped our session or tree
// connection (idle timeout, NAS restart, credential change) while the TCP
// socket is still open. go-smb2 reports them as a *smb2.ResponseError.
const (
	statusNetworkNameDeleted   = 0xC00000C9
	statusUserSessionDeleted   = 0xC0000203
	statusNetworkSessionExpire = 0xC000035C
)

// probeRoot checks that a share still answers; a variable so tests can fake it.
var probeRoot = func(fs *smb2.Share) error {
	_, err := fs.Stat(".")
	return err
}

// sessionLost reports whether err means fs's session is unusable and a redial
// would help: a broken socket (a Wi-Fi/route change or sleep), or the server
// having dropped the session. Some servers (the UNAS among them) answer
// requests on a long-idle session with a plain "access denied", which is
// indistinguishable from a directory we really can't read, so for that the
// share root is probed: if even it is denied, the session is the problem.
func sessionLost(fs *smb2.Share, err error) bool {
	var te *smb2.TransportError
	if errors.As(err, &te) {
		return true
	}
	if isSessionStatus(err) {
		return true
	}
	if errors.Is(err, os.ErrPermission) {
		perr := probeRoot(fs)
		return perr != nil && (errors.Is(perr, os.ErrPermission) || isSessionStatus(perr) || errors.As(perr, &te))
	}
	return false
}

func isSessionStatus(err error) bool {
	var re *smb2.ResponseError
	if !errors.As(err, &re) {
		return false
	}
	switch re.Code {
	case statusNetworkNameDeleted, statusUserSessionDeleted, statusNetworkSessionExpire:
		return true
	}
	return false
}

// reconnect replaces the session that produced dead. Concurrent callers that
// failed on the same session (a Walk has many in flight) redial only once:
// later ones see c.fs has already changed and just use the new share.
func (c *Client) reconnect(dead *smb2.Share) (*smb2.Share, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fs == nil {
		return nil, fmt.Errorf("not connected")
	}
	if c.fs != dead {
		return c.fs, nil
	}

	conn, sess, fs, err := dialFunc(c.host, c.share, c.user, c.pass)
	if err != nil {
		return nil, err
	}
	// The old conn is dead; closing it directly avoids Umount/Logoff
	// round trips that would just fail.
	c.conn.Close()
	c.conn, c.sess, c.fs = conn, sess, fs
	return fs, nil
}

// Ping verifies the share is reachable by statting its root.
func (c *Client) Ping() error {
	return c.do(func(fs *smb2.Share) error {
		_, err := fs.Stat(".")
		return err
	})
}

// Entry describes one file or directory found while crawling.
type Entry struct {
	Path    string // share-relative, forward-slash separated, e.g. "docs/budget.xlsx"
	Name    string
	IsDir   bool
	Size    int64
	ModTime int64 // unix seconds
}

// Stat returns metadata for a single share-relative path, or ok=false if
// it doesn't exist — e.g. a change-notify event for a file that was
// already removed again by the time it's processed.
func (c *Client) Stat(path string) (Entry, bool, error) {
	var info os.FileInfo
	err := c.do(func(fs *smb2.Share) (err error) {
		info, err = fs.Stat(toSMBPath(path))
		return err
	})
	if err != nil {
		if os.IsNotExist(err) {
			return Entry{}, false, nil
		}
		return Entry{}, false, fmt.Errorf("stat %q: %w", path, err)
	}

	return Entry{
		Path:    strings.Trim(path, "/"),
		Name:    info.Name(),
		IsDir:   info.IsDir(),
		Size:    info.Size(),
		ModTime: info.ModTime().Unix(),
	}, true, nil
}

// Walk recursively lists every entry under root ("" or "." for share root),
// calling fn for each file and directory found. Directory listings fan out
// across a bounded pool of goroutines sharing the one SMB session (see
// walkConcurrency), rather than listing one directory at a time.
//
// A directory that fails to list doesn't abort the walk — this is
// best-effort, since a permission error or a transient failure on one
// subtree shouldn't prevent indexing everything else reachable. Every such
// error is recorded and returned together (via errors.Join) once the walk
// finishes; a nil return means every directory was listed cleanly.
func (c *Client) Walk(root string, fn func(Entry)) error {
	c.mu.Lock()
	connected := c.fs != nil
	c.mu.Unlock()
	if !connected {
		return fmt.Errorf("not connected")
	}
	readDir := func(dir string) (infos []os.FileInfo, err error) {
		err = c.do(func(fs *smb2.Share) (err error) {
			infos, err = fs.ReadDir(dir)
			return err
		})
		return infos, err
	}
	return errors.Join(walk(toSMBPath(root), readDir, fn)...)
}

// walk drives the actual traversal against a readDir function, kept
// separate from Client.Walk so it can be exercised with a fake directory
// tree in tests without a real SMB session.
func walk(root string, readDir func(dir string) ([]os.FileInfo, error), fn func(Entry)) []error {
	q := newDirQueue()
	q.push(root)

	var mu sync.Mutex
	var errs []error

	var workers sync.WaitGroup
	workers.Add(walkConcurrency)
	for i := 0; i < walkConcurrency; i++ {
		go func() {
			defer workers.Done()
			for {
				dir, ok := q.pop()
				if !ok {
					return
				}

				infos, err := readDir(dir)
				if err != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("readdir %q: %w", dir, err))
					mu.Unlock()
					q.done()
					continue
				}

				for _, info := range infos {
					name := info.Name()
					smbPath := name
					if dir != "" && dir != "." {
						smbPath = dir + `\` + name
					}

					entry := Entry{
						Path:    toSlashPath(smbPath),
						Name:    name,
						IsDir:   info.IsDir(),
						Size:    info.Size(),
						ModTime: info.ModTime().Unix(),
					}
					fn(entry)
					if entry.IsDir {
						q.push(smbPath)
					}
				}
				q.done()
			}
		}()
	}
	workers.Wait()

	return errs
}

// dirQueue is an unbounded queue of pending directory paths for the walk
// worker pool, tracking in-flight work so pop() can tell a caller "nothing
// left to do" apart from "nothing available right now". A plain buffered
// channel doesn't work here: workers both consume and produce (a listed
// directory's subdirectories go back on the queue), so a bounded channel
// can deadlock if every worker is blocked trying to push new work while
// none are left to drain it.
type dirQueue struct {
	mu      sync.Mutex
	cond    *sync.Cond
	items   []string
	pending int
	closed  bool
}

func newDirQueue() *dirQueue {
	q := &dirQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// push adds a directory to the queue, counting it as pending work.
func (q *dirQueue) push(dir string) {
	q.mu.Lock()
	q.pending++
	q.items = append(q.items, dir)
	q.mu.Unlock()
	q.cond.Broadcast()
}

// pop blocks until a directory is available, returning ok=false once the
// queue is fully drained: no items queued and nothing still being
// processed that could queue more.
func (q *dirQueue) pop() (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.items) == 0 {
		return "", false
	}
	item := q.items[len(q.items)-1]
	q.items = q.items[:len(q.items)-1]
	return item, true
}

// done marks one previously popped directory as fully handled, including
// any subdirectories it queued. Once nothing is pending anywhere, the
// queue closes and every blocked pop() wakes up and returns.
func (q *dirQueue) done() {
	q.mu.Lock()
	q.pending--
	if q.pending == 0 {
		q.closed = true
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

// Open opens a file for reading, given a share-relative slash path. The
// returned handle implements io.ReaderAt + io.Seeker, suitable for
// http.ServeContent.
func (c *Client) Open(path string) (File, os.FileInfo, error) {
	if !ValidPath(path) {
		return nil, nil, fmt.Errorf("invalid path %q", path)
	}
	smbPath := toSMBPath(path)
	var f *smb2.File
	err := c.do(func(fs *smb2.Share) (err error) {
		f, err = fs.Open(smbPath)
		return err
	})
	if err != nil {
		return nil, nil, fmt.Errorf("open %q: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, fmt.Errorf("stat %q: %w", path, err)
	}
	return f, info, nil
}

// ValidPath reports whether p is a share-relative path a caller may ask for:
// no NUL byte and no ".." segment, checked with both separators because SMB
// treats a backslash as one. The SMB server enforces its own share boundary,
// but nothing here should hand it a path that tries to leave.
func ValidPath(p string) bool {
	if strings.ContainsRune(p, 0) {
		return false
	}
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return false
		}
	}
	return true
}

func toSMBPath(path string) string {
	path = strings.Trim(path, "/")
	if path == "" {
		return "."
	}
	return strings.ReplaceAll(path, "/", `\`)
}

func toSlashPath(path string) string {
	return strings.ReplaceAll(path, `\`, "/")
}
