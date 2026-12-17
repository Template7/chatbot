// Command chatbot serves the Template7 AI assistant.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"

	"github.com/Template7/chatbot/internal/agent"
	"github.com/Template7/chatbot/internal/backend"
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

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)

	be := backend.New(env("BACKEND_URL", "http://localhost:8080"), nil)
	// The client reads ANTHROPIC_API_KEY (or an `ant auth login` profile).
	a := agent.New(agent.Claude{Client: anthropic.NewClient()}, be, agent.Config{
		Model:    env("CHAT_MODEL", "claude-opus-5-5"),
		Effort:   env("CHAT_EFFORT", "low"),
		MaxSteps: envInt("CHAT_MAX_STEPS", 8),
	}, log)
	st := store.New(time.Duration(envInt("CHAT_IDLE_MINUTES", 60))*time.Minute, envInt("CHAT_MAX_CONVERSATIONS", 5))
	srv := server.New(be, a, st, envInt("CHAT_RATE_PER_MINUTE", 10), log)

	addr := env("LISTEN_ADDR", ":8090")
	// no WriteTimeout: answers stream for up to the turn timeout
	hs := &http.Server{Addr: addr, Handler: srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 120 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		log.Info("listening", "addr", addr)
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
