// Command go-llm-mcp runs the go-llm MCP server as a standalone binary.
// It supports stdio and HTTP transports. HTTP serves HTTP/1.1 and HTTP/2,
// in cleartext on loopback or over TLS.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/mcp"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/provider"
)

type destinationGrants []string

func (*destinationGrants) String() string { return "" }

func (g *destinationGrants) Set(value string) error {
	*g = append(*g, value)
	return nil
}

func (g destinationGrants) policy() (provider.DestinationPolicy, error) {
	destinations := make([]provider.Destination, 0, len(g))
	for _, value := range g {
		destination, err := provider.ParseDestinationFlag(value)
		if err != nil {
			// Never echo the raw flag: it may carry the very credential the
			// destination identity refuses to hold.
			return provider.DestinationPolicy{}, fmt.Errorf("-allow-destination: %w", err)
		}
		destinations = append(destinations, destination)
	}
	return provider.NewDestinationPolicy(destinations...), nil
}

// bearerTokenEnv names the environment variable that enables bearer
// authentication on the HTTP transport.
const bearerTokenEnv = "GO_LLM_MCP_TOKEN"

// bearerTokenOption returns the option that requires bearerTokenEnv's value as
// the HTTP bearer token. It returns nil, with no error, when the transport is
// not http (the environment is not read at all) or the variable is unset. A
// variable that is set but empty is an error rather than "off", so an empty
// value cannot silently disable authentication. The value's grammar is
// checked by mcp.NewServer; neither error names the value.
func bearerTokenOption(transport string, lookup func(string) (string, bool)) (mcp.Option, error) {
	if transport != "http" {
		return nil, nil
	}
	token, ok := lookup(bearerTokenEnv)
	if !ok {
		return nil, nil
	}
	if token == "" {
		return nil, fmt.Errorf("%s is set but empty; unset it to disable HTTP authentication", bearerTokenEnv)
	}
	return mcp.WithHTTPBearerToken(token), nil
}

func main() {
	transport := flag.String("transport", "stdio", "Transport mode: stdio or http (http reads GO_LLM_MCP_TOKEN for optional bearer authentication)")
	addr := flag.String("addr", "127.0.0.1:8080", "HTTP listen address")
	ollamaURL := flag.String("ollama-url", "", "Ollama server URL (default: from config or http://localhost:11434)")
	configPath := flag.String("config", "", "Path to models.json (default: auto-discover)")
	ragDB := flag.String("rag-db", "", "RAG database path (default: ~/.local/share/go-llm/rag.db)")
	conversationDB := flag.String("conversation-db", "", "Transcript database path for opt-in conversation persistence (default: disabled). Stores UNREDACTED prompts and responses locally; do not commit or share the database.")
	agentMemoryDB := flag.String("agent-memory-db", "", "Agent-memory record DB path (enables agent_memory_* tools; default: disabled)")
	noRAG := flag.Bool("no-rag", false, "Disable RAG tools")
	tlsCert := flag.String("tls-cert", "", "TLS certificate file (enables HTTPS)")
	tlsKey := flag.String("tls-key", "", "TLS private key file")
	var allowDestinations destinationGrants
	flag.Var(&allowDestinations, "allow-destination", "Allow exact remote destination \"<provider>/<canonical base URL>\" (repeatable)")
	flag.Parse()

	destinationPolicy, err := allowDestinations.policy()
	if err != nil {
		log.Fatal(err)
	}
	opts := []mcp.Option{
		mcp.WithDestinationPolicy(destinationPolicy),
		mcp.WithCredentialStore(providerbootstrap.CommandCredentialStore()),
	}
	bearerOpt, err := bearerTokenOption(*transport, os.LookupEnv)
	if err != nil {
		log.Fatal(err)
	}
	// The options loop calls every option, so a nil one would panic.
	if bearerOpt != nil {
		opts = append(opts, bearerOpt)
	}
	if *ollamaURL != "" {
		opts = append(opts, mcp.WithOllamaURL(*ollamaURL))
	}
	if *configPath != "" {
		opts = append(opts, mcp.WithConfig(*configPath))
	}
	if *ragDB != "" {
		opts = append(opts, mcp.WithRAGPath(*ragDB))
	}
	if *conversationDB != "" {
		opts = append(opts, mcp.WithTranscriptStore(*conversationDB))
	}
	if *agentMemoryDB != "" {
		opts = append(opts, mcp.WithAgentMemoryPath(*agentMemoryDB))
	}
	if *noRAG {
		opts = append(opts, mcp.WithRAGDisabled())
	}
	if *tlsCert != "" || *tlsKey != "" {
		if *tlsCert == "" {
			log.Fatal("--tls-cert is required when --tls-key is provided")
		}
		if *tlsKey == "" {
			log.Fatal("--tls-key is required when --tls-cert is provided")
		}
		opts = append(opts, mcp.WithTLS(*tlsCert, *tlsKey))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := mcp.NewServer(ctx, opts...)
	if err != nil {
		if errors.Is(err, mcp.ErrInvalidHTTPBearerToken) {
			log.Fatalf("%s: %v", bearerTokenEnv, err)
		}
		log.Fatalf("failed to create server: %v", createServerErr(err))
	}

	// Handle shutdown signals by cancelling the transport context so ListenHTTP
	// (or ListenStdio) drains in-flight requests before main tears down stores
	// and exits.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(sigCh)

	stopSignalWatch := make(chan struct{})
	signalWatchDone := make(chan struct{})
	go func() {
		defer close(signalWatchDone)
		select {
		case sig := <-sigCh:
			fmt.Fprintf(os.Stderr, "received %s, shutting down...\n", sig)
			cancel()
		case <-stopSignalWatch:
		}
	}()

	var serveErr error
	switch *transport {
	case "stdio":
		serveErr = srv.ListenStdio(ctx)
		if errors.Is(serveErr, context.Canceled) && ctx.Err() != nil {
			serveErr = nil
		}
	case "http":
		fmt.Fprintf(os.Stderr, "go-llm MCP server listening on %s\n", *addr)
		serveErr = srv.ListenHTTP(ctx, *addr)
	default:
		close(stopSignalWatch)
		<-signalWatchDone
		_ = srv.Close()
		log.Fatalf("unknown transport: %q (use stdio or http)", *transport)
	}

	close(stopSignalWatch)
	<-signalWatchDone

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		fmt.Fprintf(os.Stderr, "shutdown error: %v\n", err)
		if serveErr == nil {
			serveErr = err
		}
	}

	if serveErr != nil {
		log.Fatalf("%s server error: %v", *transport, serveErr)
	}
}

// createServerErr appends the -config remedy to a working-directory key
// refusal. A database the server could not open (-rag-db,
// -conversation-db, -agent-memory-db) becomes its store and a bounded cause:
// the opener's error can quote the flag's value, a file: URI's query
// included (#891). Every other error passes through unchanged.
func createServerErr(err error) error {
	if d, ok := config.DiagnosticOf(err); ok && d.Code == config.CodeKeyReferenceRefused {
		return fmt.Errorf("%w; pass -config ./models.json to use this file's key references, or set GO_LLM_CONFIG", err)
	}
	var store *mcp.StoreOpenError
	if errors.As(err, &store) {
		var legacy *memory.LegacyKeyDirError
		if errors.As(store.Err, &legacy) {
			// The old directory name can include the raw URI and its query.
			return fmt.Errorf("open %s: move the signing-key directory from <original database argument>.keys to <resolved database file>.keys and reopen", store.Store)
		}
		return fmt.Errorf("open %s: %s", store.Store, sqlitedsn.DisplayCause(store.Err))
	}
	return err
}
