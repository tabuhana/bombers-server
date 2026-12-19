// Package console is the server's interactive admin surface: a Minecraft-style
// stdin command loop. A bare `bombers` opens it as its own process against the
// server's database; `bombers start --foreground` runs it inside the server
// (skip it with --headless). Whoever is at the local terminal is the operator by
// definition — there is no auth here. Beyond introspection and `stop`, it
// publishes nodes, games and packs (the admin-gated HTTP routes are the other
// way in), administers users (`ban`, `deluser`), manages sign-in, and is the
// root of trust for the admin role (`admin`/`unadmin`) — no endpoint grants it.
package console

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tabuhana/bombers-server/internal/media"
)

// How long any single console command may hold a DB connection. It bounds work and
// never a conversation: a command that asks the operator something takes its context
// for what follows from confirm, after the answer.
const commandTimeout = 5 * time.Second

// errStop is the sentinel a command returns to end the loop and shut the
// server down; it keeps the registry uniform (every command is just a run fn).
var errStop = errors.New("stop requested")

// objectStore is the narrow slice of the media storage that the account
// clean-up helpers (removeProfileMedia, removeMessageImages) need, so their
// tests can hand in a stub. The Console itself holds the full media.Store,
// because a staged publish, its sweep and an unpublish's file removal are the
// stores' own functions and take the whole store; a real store satisfies both.
type objectStore interface {
	Ping(ctx context.Context) error
	// Publishing a game writes its assets; unpublishing removes them. The
	// console needs exactly this much of the media store and no more.
	PutObject(ctx context.Context, key string, data []byte, contentType string) error
	RemovePrefix(ctx context.Context, prefix string) error
}

// Console owns the interactive loop: a small registry of commands dispatched
// over lines read from stdin.
type Console struct {
	pool      *pgxpool.Pool
	media     media.Store
	startedAt time.Time
	host      string
	port      string
	in        io.Reader
	out       io.Writer
	commands  []command
	// scanner is created by Run and shared with confirm(): a second scanner over
	// the same reader would buffer ahead and swallow the next command.
	scanner *bufio.Scanner
}

type command struct {
	name    string
	aliases []string
	help    string
	run     func(ctx context.Context, c *Console, args []string) error
}

func New(pool *pgxpool.Pool, store media.Store, startedAt time.Time, host, port string) *Console {
	return &Console{
		pool:      pool,
		media:     store,
		startedAt: startedAt,
		host:      host,
		port:      port,
		in:        os.Stdin,
		out:       os.Stdout,
		commands:  builtins(),
	}
}

// ReachableURLs lists the base URLs this server answers on, given its bind host
// and port. A wildcard bind ("" or 0.0.0.0 / ::) is expanded to localhost plus
// every non-loopback IPv4 the machine has — so a LAN self-hoster sees the exact
// address to hand a client — while a concrete host is returned as-is. Shared by
// the startup log and the console `address` command.
func ReachableURLs(host, port string) []string {
	if host != "" && host != "0.0.0.0" && host != "::" {
		return []string{fmt.Sprintf("http://%s:%s", host, port)}
	}
	urls := []string{fmt.Sprintf("http://localhost:%s", port)}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return urls
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() {
			continue
		}
		if ip4 := ipnet.IP.To4(); ip4 != nil {
			urls = append(urls, fmt.Sprintf("http://%s:%s", ip4, port))
		}
	}
	return urls
}

// Interactive reports whether f looks like an interactive terminal (a
// character device). Piped, redirected, or absent stdin is not — the caller
// should run headless instead of spinning on an instant EOF (e.g. under a
// service manager or `< /dev/null`).
func Interactive(f *os.File) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// Run reads and dispatches commands until the operator asks to stop (returns
// true) or stdin ends/fails (returns false — the caller should fall back to
// signal-waiting and keep serving, exactly like --headless).
func (c *Console) Run() bool {
	scanner := bufio.NewScanner(c.in)
	c.scanner = scanner
	for {
		fmt.Fprint(c.out, "bombers> ")
		if !scanner.Scan() {
			fmt.Fprintln(c.out)
			return false
		}
		fields := strings.Fields(scanner.Text())
		if len(fields) == 0 {
			continue
		}
		cmd := c.lookup(fields[0])
		if cmd == nil {
			fmt.Fprintf(c.out, "unknown command %q — try \"help\"\n", fields[0])
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
		err := cmd.run(ctx, c, fields[1:])
		cancel()
		if errors.Is(err, errStop) {
			return true
		}
		if err != nil {
			fmt.Fprintf(c.out, "error: %v\n", err)
		}
	}
}

func (c *Console) lookup(name string) *command {
	name = strings.ToLower(name)
	for i := range c.commands {
		cmd := &c.commands[i]
		if cmd.name == name {
			return cmd
		}
		for _, alias := range cmd.aliases {
			if alias == name {
				return cmd
			}
		}
	}
	return nil
}

// confirm asks a destructive command's question and reports whether the operator
// typed `expect` exactly. Typing the name back is deliberately more friction
// than "y" — this is the one place the console destroys data.
//
// On a yes it hands back the context for the work that follows, with a deadline that
// starts NOW, after the answer. The context a command was called with began when the
// command did, before the operator was asked, so a person reading the question and
// typing a name was spending its clock: a slow confirmation expired it, and the work
// then failed, or failed after the database had already acted. A confirmation is a
// person and is never on the clock, so the only way on from one is through this context
// and a command must not touch its own ctx again after calling confirm. On a no there is
// nothing to cancel, and the cancel func is safe to call and to defer either way.
//
// Without a live input scanner (a piped or absent stdin) it answers NO: an
// irreversible action must never proceed just because nobody could be asked.
func (c *Console) confirm(prompt, expect string) (work context.Context, cancel context.CancelFunc, ok bool) {
	no := func() (context.Context, context.CancelFunc, bool) { return nil, func() {}, false }
	if c.scanner == nil {
		fmt.Fprintln(c.out, "  (no interactive input — refusing)")
		return no()
	}
	fmt.Fprint(c.out, prompt)
	if !c.scanner.Scan() || strings.TrimSpace(c.scanner.Text()) != expect {
		return no()
	}
	work, cancel = context.WithTimeout(context.Background(), commandTimeout)
	return work, cancel, true
}
