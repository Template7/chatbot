// Command chatbot serves the Template7 AI assistant.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
	_ "time/tzdata" // TZ works in a container without zoneinfo files

	"github.com/Template7/chatbot/internal/agent"
	"github.com/Template7/chatbot/internal/backend"
	"github.com/Template7/chatbot/internal/llm"
	"github.com/Template7/chatbot/internal/llm/claude"
	"github.com/Template7/chatbot/internal/llm/gemini"
	"github.com/Template7/chatbot/internal/server"
	"github.com/Template7/chatbot/internal/store"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(key)); err == nil {
		return v
	}
	return def
}

// newModel picks the model provider. It is fixed for the life of the process:
// conversations keep each provider's own message format.
func newModel(ctx context.Context, provider, model, effort string) (llm.Model, string, error) {
	switch provider {
	case "claude":
		// The client reads ANTHROPIC_API_KEY (or an `ant auth login` profile).
		m := claude.New(model, effort)
		return m, m.Model, nil
	case "gemini":
		if os.Getenv("GEMINI_API_KEY") == "" && os.Getenv("GOOGLE_API_KEY") == "" {
			return nil, "", errors.New("CHAT_PROVIDER=gemini needs GEMINI_API_KEY")
		}
		m, err := gemini.New(ctx, model, effort)
		if err != nil {
			return nil, "", err
		}
		return m, m.Model, nil
	default:
		return nil, "", fmt.Errorf("CHAT_PROVIDER %q: want claude or gemini", provider)
	}
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)

	be := backend.New(env("BACKEND_URL", "http://localhost:8080"), nil)
	provider := env("CHAT_PROVIDER", "claude")
	model, modelName, err := newModel(context.Background(), provider, os.Getenv("CHAT_MODEL"), env("CHAT_EFFORT", "low"))
	if err != nil {
		log.Error("model", "err", err)
		os.Exit(1)
	}
	a := agent.New(model, be, agent.Config{MaxSteps: envInt("CHAT_MAX_STEPS", 8)}, log)
	st := store.New(time.Duration(envInt("CHAT_IDLE_MINUTES", 60))*time.Minute, envInt("CHAT_MAX_CONVERSATIONS", 5))
	srv := server.New(be, a, st, envInt("CHAT_RATE_PER_MINUTE", 10), log)

	addr := env("LISTEN_ADDR", ":8090")
	// no WriteTimeout: answers stream for up to the turn timeout
	hs := &http.Server{Addr: addr, Handler: srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 120 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		log.Info("listening", "addr", addr, "provider", provider, "model", modelName, "timezone", time.Now().Format("MST -07:00"))
		if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("serve", "err", err)
			os.Exit(1)
		}
	}()
	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = hs.Shutdown(shutdown)
}
