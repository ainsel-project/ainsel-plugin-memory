// Command plugin runs the memory plugin: it serves the embedded manifest,
// a health check, the embedded UI bundle and skill documents, the backend API and
// the MCP endpoint from one port.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	memory "github.com/ainsel-project/ainsel-plugin-memory"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/activity"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/api"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/caller"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dream"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/dreamqueue"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hub"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/hubapi"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/manifest"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/mcp"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/mem0"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/reconcile"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/secret"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/server"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/settings"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/setup"
	"github.com/ainsel-project/ainsel-plugin-memory/internal/visibility"
)

// shutdownTimeout bounds the graceful shutdown, so a stuck request cannot hold
// the pod past the point Kubernetes wants it gone.
const shutdownTimeout = 10 * time.Second

// Request timeouts for the server. Without them a connection that opens and
// never finishes its request (Slowloris) holds a goroutine and a fd forever,
// and a plugin has no other client than the hub to negotiate that with.
//
// WriteTimeout is the ceiling on one response, an open SSE stream included, so
// a plugin whose tool call streams for longer raises it (or moves the long
// stream to its own handler) rather than losing the call at the ceiling.
//
// The ceiling has to clear the longest call the plugin makes, not match it. One
// tools/call can stack three legs of 10 s each — the credential resolved at the hub,
// the visibility check at the hub, the mem0 call, each bounded by its own client — and
// a degraded hub and mem0 use the whole of it: at 30 s the request is cut exactly at
// the boundary and the caller sees a transport error for an answer that was on its way.
// 45 s leaves the sum room to arrive.
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 15 * time.Second
	writeTimeout      = 45 * time.Second
	idleTimeout       = 60 * time.Second
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("plugin: %v", err)
	}
}

// backgroundPersonas is the mcp package's PersonaReader: the hub's persona read, made with
// the plugin's background credential. It lives here so that internal/mcp need not know
// what a credential is, nor import the setup package that mints one.
type backgroundPersonas struct {
	hub  hubapi.Hub
	cred func(context.Context) (string, error)
}

func (b backgroundPersonas) PersonaOf(ctx context.Context, agentID string) (string, string, error) {
	credential, err := b.cred(ctx)
	if err != nil {
		return "", "", fmt.Errorf("background credential: %w", err)
	}
	return b.hub.PersonaOf(ctx, credential, agentID)
}

func run() error {
	// Parse the embedded manifest once, at startup: a template whose manifest
	// does not validate is broken at its root, and the version the API reports
	// comes from it so the two can never disagree.
	m, err := manifest.Parse(memory.ManifestJSON)
	if err != nil {
		return fmt.Errorf("embedded manifest is invalid: %w", err)
	}

	// The manifest is what the hub proxies by and the mounts are what this
	// binary serves; if a rename moved one and not the other, or a declared skill
	// is not a document the binary holds, the plugin would start Ready and answer
	// nothing. Refuse to start instead.
	if err := server.CheckManifestRoutes(m, memory.Skills()); err != nil {
		return fmt.Errorf("manifest paths do not match the routes the server mounts: %w", err)
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	// Where the plugin reaches the hub to ask about the caller, and about which agents that
	// caller may read. In the cluster the chart sets it to the hub's Service; unset — a
	// plugin run on its own — there is no hub to reach and the plugin answers what it can
	// without one: the console's views then say they cannot tell what there is to see.
	hubURL := os.Getenv("HUB_URL")
	hubClient := hub.NewClient(hubURL)

	// Which agents a caller may read is the hub's answer, asked as that caller. The tools and
	// the console's views ask the same question, so they get the same checker: one hub client,
	// one lookup, and no route deciding on its own who may see what.
	vis := visibility.NewChecker(hubClient)

	// The mem0 server the memories live on. The chart requires it, because a memory
	// plugin with no memory server is an install that answers every call with
	// "mem0 unreachable" while looking healthy; run on its own, without it, the tools
	// are still listed and say what is missing rather than pretending the agent has
	// nothing stored.
	mem := mem0Client(os.Getenv("MEM0_URL"), os.Getenv("MEM0_API_KEY"))
	if mem == nil {
		log.Printf("MEM0_URL is unset: the memory tools will refuse their calls")
	}

	// Where the log of memory calls is kept. The chart mounts a volume here, which is
	// what makes the history of a run outlive the pod that made it; the console's
	// views read this log back, so a store that cannot be opened is not a plugin that
	// works and forgets.
	dataDir := resolveDataDir(os.Getenv("DATA_DIR"))
	actLog, err := activity.Open(dataDir)
	if err != nil {
		return fmt.Errorf("activity log: %w", err)
	}
	defer func() {
		if cerr := actLog.Close(); cerr != nil {
			log.Printf("activity log: %v", cerr)
		}
	}()

	// Platform-wide memory settings: another table in the same SQLite file.
	memSettings, err := settings.OpenStore(dataDir)
	if err != nil {
		return fmt.Errorf("settings store: %w", err)
	}
	defer func() {
		if cerr := memSettings.Close(); cerr != nil {
			log.Printf("settings store: %v", cerr)
		}
	}()

	// The install table — which agents this plugin has wired — lives in the same
	// SQLite file as the activity log: one volume, one file, two tables with two
	// purposes. It is what the wizard's remove knows what to take back with, and
	// what the re-apply loop works down.
	installs, err := setup.OpenStore(dataDir)
	if err != nil {
		return fmt.Errorf("setup store: %w", err)
	}
	defer func() {
		if cerr := installs.Close(); cerr != nil {
			log.Printf("setup store: %v", cerr)
		}
	}()

	// Setup and the loop need the hub: without one there is nothing to wire and
	// nothing to keep wired. The nil check is spelled here rather than left to the
	// interface, because a typed nil stored in an interface is not == nil, and every
	// consumer below asks exactly that question.
	var setupHub setup.Hub
	if h := setup.NewHub(hubClient); h != nil {
		setupHub = h
	}

	// Which agent each dreamer dreams for: another table in the same SQLite file. The dream
	// tools read it on every call, so a binding change needs no restart.
	binds, err := dream.OpenStore(dataDir)
	if err != nil {
		return fmt.Errorf("dream store: %w", err)
	}
	defer func() {
		if cerr := binds.Close(); cerr != nil {
			log.Printf("dream store: %v", cerr)
		}
	}()

	// The dream queue — runs, rounds and who is next — is another table set in the same
	// SQLite file. Its driver is the only code that enables a dreamer's trigger.
	queue, err := dreamqueue.OpenStore(dataDir)
	if err != nil {
		return fmt.Errorf("dream queue store: %w", err)
	}
	defer func() {
		if cerr := queue.Close(); cerr != nil {
			log.Printf("dream queue store: %v", cerr)
		}
	}()

	// The dream context carries the target's persona, which only the plugin's own
	// credential may read (the dreamer's has no personas:read). Without a hub there is
	// nobody to ask, and the tools answer with an empty persona.
	var personas mcp.PersonaReader
	if setupHub != nil && hubURL != "" {
		personas = backgroundPersonas{hub: hubapi.New(hubURL), cred: setupHub.BackgroundCredential}
	}

	// The key that seals the dreaming provider key in the settings. Without it nothing
	// seals or opens a key: dreaming cannot be turned on and no dreamer is created or
	// re-keyed; memory and teardown are unaffected. The error names the problem, never
	// the value.
	box, err := secret.FromEnv(os.Getenv("DREAMING_KEY"))
	if err != nil {
		log.Printf("DREAMING_KEY: %v: dreaming cannot be turned on", err)
	}

	// The queue driver starts one dreamer at a time; the setup API asks it to run now
	// and to report the queue.
	driver := &dreamqueue.Driver{Hub: setupHub, Binds: binds, Settings: memSettings, Q: queue}

	// kick runs a reconcile pass at once; the setup API holds the same channel and
	// sends on it without blocking.
	kick := make(chan struct{}, 1)

	// One setup handler serves both the console's admin routes and the MCP admin tools,
	// which replay those routes: the same gate and validation behind either door.
	setupHandler := api.NewSetup(setupHub, installs, binds, memSettings, &api.Dreaming{Box: box, Driver: driver, Queue: queue, Activity: actLog}, kick)

	// pluginApi 1.2 is the signed caller context: from it on the hub signs every
	// request it sends here, and the plugin must refuse any that arrives unsigned. A
	// manifest whose version cannot be read does not fall back to the unsigned headers —
	// an identity check that switches itself off on a typo is no check.
	var contextVerifier server.ContextGuard
	signed, err := manifest.AtLeast(m.PluginAPI, "1.2")
	if err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	if signed {
		contextVerifier = hub.NewContextVerifier(m.ID)
	}

	srv := &http.Server{
		Addr:              ":" + port,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		Handler: server.New(server.Config{
			ManifestJSON: memory.ManifestJSON,
			UI:           memory.UI(),
			Skills:       memory.Skills(),
			MCP:          mcp.NewHandler(m.Version, caller.New(hubClient), mem, actLog, vis, binds, personas, memSettings, mcp.WithSetup(setupHandler)),
			// The console's views, over the same hub the tools ask with — and the same mem0 and
			// activity log the tools write. Every read they make is made as the caller on the
			// request, which is the API's own rule and not something the mount can arrange.
			API: api.NewMemory(hubapi.New(hubURL), mem, actLog, vis),
			// The wizard's routes: same hub client, same caller-on-the-request rule,
			// and the install table just opened. The gate inside refuses everyone the
			// manifest's admin page is not for.
			Setup:           setupHandler,
			Version:         m.Version,
			ContextVerifier: contextVerifier,
		}),
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The re-apply loop: once at start, then every ten minutes, as the plugin's own
	// identity. It is the promise behind the wizard — a wiring that a recreated image
	// breaks is a wiring the plugin puts back — and it runs only where a hub does.
	if setupHub != nil {
		loop := reconcile.Loop{Hub: setupHub, Store: installs, Binds: binds, Box: box, Settings: memSettings, Mem: mem, Act: actLog, Kick: kick, Every: reconcile.DefaultEvery}
		go func() {
			// Per-agent dreaming (#33) becomes the one setting before the loop's first
			// pass, so its bindings are never read as "dreaming off". It runs here, off the
			// serving path, so a slow hub does not hold up the listener; a failure is
			// retried by the loop, which converges nothing until adoption succeeds.
			if err := setup.AdoptBindings(ctx, setupHub, binds, memSettings); err != nil {
				log.Printf("dreaming: adopting the per-agent dreamers failed, the loop will retry: %v", err)
			}
			loop.Run(ctx)
		}()
		// The queue driver starts one dreamer at a time, beside the loop: the loop keeps
		// every dreamer's trigger disabled, the driver enables one for a single minute.
		go driver.Run(ctx)
	}

	serveErr := make(chan error, 1)
	go func() {
		log.Printf("plugin %s listening on %s", m.ID, srv.Addr)
		// ErrServerClosed is the expected result of Shutdown, not a failure.
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		log.Printf("signal received, shutting down (up to %s for in-flight requests)", shutdownTimeout)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

// mem0Client is the mem0 server from the environment: MEM0_URL, and the optional
// MEM0_API_KEY the chart reads out of a Secret. An empty address is no mem0 at all —
// and so no client, rather than one whose every call fails on a malformed URL: the
// tools answer that case as "mem0 is not configured", which is the truth about the
// plugin rather than about the agent's memory.
func mem0Client(url, apiKey string) *mem0.Client {
	if url == "" {
		return nil
	}
	return mem0.New(url, apiKey, nil)
}

// defaultDataDir is where the activity log goes when nothing says otherwise — a
// directory next to the binary, which is what a plugin run outside the cluster has.
// The chart pins DATA_DIR to its volume mount instead.
const defaultDataDir = "./data"

// resolveDataDir is the one place the fallback is spelled, so the default and the
// variable that overrides it cannot disagree.
func resolveDataDir(dir string) string {
	if dir == "" {
		return defaultDataDir
	}
	return dir
}
