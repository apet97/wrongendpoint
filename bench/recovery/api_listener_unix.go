//go:build unix

package recovery

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// APIListener keeps the public fixture address bound through restarts. Older
// reference executables ignore serve arguments. They bind an ephemeral loopback
// socket instead. No application bytes may leave the fixture listener until
// the kernel lists the opposite end of that exact connection under the child.
type APIListener struct {
	file    *os.File
	addr    string
	relay   net.Listener
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	mu      sync.Mutex
	process *os.Process
	target  string
	proofs  chan peerCheck
}

func NewAPIListener(bin string, file *os.File, addr string) (*APIListener, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	probe := exec.CommandContext(ctx, bin, "serve", "-h")
	probe.Env = []string{} // No database or credentials, even for a pre-flag binary.
	output, _ := probe.CombinedOutput()
	cancel()
	a := &APIListener{file: file, addr: addr}
	mode := os.Getenv("WE_BENCH_API_TRANSPORT")
	if mode != "" && mode != "peer-checked" {
		return nil, errors.New("unsupported benchmark API transport")
	}
	if mode == "" && bytes.Contains(output, []byte("-listen-fd")) {
		return a, nil
	}
	if !bytes.Contains(output, []byte("-listen-fd")) && !bytes.Contains(output, []byte("WE_DATABASE_URL is required")) {
		return nil, errors.New("unrecognized control server startup interface")
	}
	if _, err := exec.LookPath("lsof"); err != nil {
		return nil, errors.New("legacy control requires lsof to verify the API peer")
	}
	ln, err := net.FileListener(file)
	if err != nil {
		return nil, err
	}
	address, err := netip.ParseAddrPort(ln.Addr().String())
	if err != nil || address.Addr() != netip.MustParseAddr("127.0.0.1") || ln.Addr().String() != addr {
		ln.Close()
		return nil, errors.New("benchmark requires the allocated loopback API listener")
	}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	a.relay = ln
	a.proofs = make(chan peerCheck, 128)
	a.wg.Go(a.verifyPeers)
	a.wg.Go(a.accept)
	return a, nil
}

func (a *APIListener) Mode() string {
	if a.relay != nil {
		return "peer-checked"
	}
	return "inherited"
}

func (a *APIListener) Configure(cmd *exec.Cmd) {
	if a.relay != nil {
		cmd.Env = append(cmd.Env, "WE_LISTEN_ADDR=127.0.0.1:0")
		return
	}
	cmd.Env = append(cmd.Env, "WE_LISTEN_ADDR="+a.addr)
	cmd.Args = append(cmd.Args, "-listen-fd=3")
	cmd.ExtraFiles = []*os.File{a.file}
}

func (a *APIListener) Started(p *os.Process) {
	if a.relay == nil {
		return
	}
	a.mu.Lock()
	a.process, a.target = p, ""
	a.mu.Unlock()
	a.wg.Go(func() {
		for a.ctx.Err() == nil && p.Signal(syscall.Signal(0)) == nil {
			for _, name := range childSockets(a.ctx, p, "LISTEN") {
				host, err := netip.ParseAddrPort(name)
				if err != nil || host.Port() == 0 || host.Addr() != netip.MustParseAddr("127.0.0.1") {
					continue
				}
				a.mu.Lock()
				if a.process == p {
					a.target = name
				}
				a.mu.Unlock()
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
}

func (a *APIListener) snapshot() (*os.Process, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.process, a.target
}

// Restrict the inventory to IPv4 TCP sockets of this child. Binding and
// verification never use a hostname, an ambient proxy, or a caller's address.
func childSockets(ctx context.Context, p *os.Process, state string) []string {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	pid := strconv.Itoa(p.Pid)
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-p", pid, "-i4TCP", "-sTCP:"+state, "-Fpn").Output()
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if lines[0] != "p"+pid {
		return nil
	}
	var names []string
	for _, line := range lines[1:] {
		if strings.HasPrefix(line, "n") {
			names = append(names, line[1:])
		}
	}
	return names
}

type peerCheck struct {
	process *os.Process
	tuple   string
	result  chan bool
}

// Kernel inventory is taken after connect. Batch simultaneous new streams so
// an API restart cannot launch a process inspection for every pending sender.
func (a *APIListener) verifyPeers() {
	for {
		var batch []peerCheck
		select {
		case <-a.ctx.Done():
			return
		case first := <-a.proofs:
			batch = append(batch, first)
		}
	collect:
		for len(batch) < cap(a.proofs) {
			select {
			case next := <-a.proofs:
				batch = append(batch, next)
			default:
				break collect
			}
		}
		p, _ := a.snapshot()
		owned := map[string]bool{}
		if p != nil {
			for _, name := range childSockets(a.ctx, p, "ESTABLISHED") {
				owned[name] = true
			}
		}
		for _, q := range batch {
			q.result <- p == q.process && owned[q.tuple]
		}
	}
}

func (a *APIListener) ownsPeer(ctx context.Context, p *os.Process, conn net.Conn) bool {
	q := peerCheck{p, conn.RemoteAddr().String() + "->" + conn.LocalAddr().String(), make(chan bool, 1)}
	// The connection may still be in the accept queue on the first inspection.
	for range 2 {
		select {
		case a.proofs <- q:
		case <-ctx.Done():
			return false
		}
		select {
		case verified := <-q.result:
			if verified {
				return p.Signal(syscall.Signal(0)) == nil
			}
		case <-ctx.Done():
			return false
		}
	}
	return false
}

func (a *APIListener) accept() {
	// Backpressure stays in the allocated listener during restarts. Each stream
	// gets at most one backend and is never retried after forwarding any byte.
	slots := make(chan struct{}, 128)
	for {
		select {
		case slots <- struct{}{}:
		case <-a.ctx.Done():
			return
		}
		front, err := a.relay.Accept()
		if err != nil {
			return
		}
		a.wg.Go(func() { defer func() { <-slots }(); defer front.Close(); a.forward(front) })
	}
}

func (a *APIListener) forward(front net.Conn) {
	ctx, cancel := context.WithTimeout(a.ctx, 5*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		p, target := a.snapshot()
		if p == nil || target == "" || p.Signal(syscall.Signal(0)) != nil {
			time.Sleep(25 * time.Millisecond)
			continue
		}
		back, err := (&net.Dialer{}).DialContext(ctx, "tcp4", target)
		if err != nil {
			return
		}
		defer back.Close()
		if !a.ownsPeer(ctx, p, back) {
			return
		}
		current, _ := a.snapshot()
		if current != p {
			return
		}
		stop := context.AfterFunc(a.ctx, func() { front.Close(); back.Close() })
		defer stop()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = io.Copy(back, front)
			back.(*net.TCPConn).CloseWrite()
		}()
		_, _ = io.Copy(front, back)
		front.Close()
		back.Close()
		<-done
		return
	}
}

func (a *APIListener) Close() {
	if a.relay != nil {
		a.cancel()
		a.relay.Close()
		a.wg.Wait()
	}
}
