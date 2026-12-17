package application

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/navikt/whodis/internal/github"
	"github.com/navikt/whodis/internal/nais"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

type App struct {
	router           http.Handler
	ghClient         *github.Client
	nais             *nais.Api
	tracer           trace.Tracer
	teamkatalogenURL string
}

type config struct {
	AppPrivateKeyPem   string
	AppClientID        string
	AppInstallationID  string
	NaisApiKeyLocation string
	GitHubTeamsToSkip  []string
	GitHubAPIURL       string
	NaisAPIURL         string
	TeamkatalogenURL   string
}

func New() (*App, error) {
	config, err := configFromEnv()
	if err != nil {
		return nil, err
	}
	gh := github.New(config.AppPrivateKeyPem, config.AppClientID, config.AppInstallationID, config.GitHubTeamsToSkip, config.GitHubAPIURL)
	naisClient := nais.New(config.NaisApiKeyLocation, config.NaisAPIURL)

	exporter, err := otlptracegrpc.New(context.Background())
	if err != nil {
		return nil, err
	}
	provider := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exporter, sdktrace.WithBatchTimeout(5*time.Second)),
	)
	otel.SetTracerProvider(provider)
	tracer := provider.Tracer("whodis")

	app := &App{
		ghClient:         gh,
		nais:             naisClient,
		tracer:           tracer,
		teamkatalogenURL: config.TeamkatalogenURL,
	}
	app.loadRoutes()
	return app, nil
}

func (a *App) Start(ctx context.Context) error {
	server := &http.Server{
		Addr:        ":8080",
		Handler:     a.router,
		ReadTimeout: 5 * time.Second,
	}

	slog.Info("Starting server")

	ch := make(chan error, 1)

	err := a.ghClient.Ping()
	if err != nil {
		ch <- err
	}

	go func() {
		err := server.ListenAndServe()
		if err != nil {
			ch <- fmt.Errorf("failed to start server: %w", err)
		}
		close(ch)
	}()

	select {
	case err = <-ch:
		return err
	case <-ctx.Done():
		timeout, cancel := context.WithTimeout(context.Background(), time.Second*10)
		defer cancel()

		return server.Shutdown(timeout)
	}
}

func configFromEnv() (*config, error) {
	requiredVars := []string{
		"GITHUB_APP_PRIVATE_KEY",
		"GITHUB_APP_CLIENT_ID",
		"GITHUB_APP_INSTALLATION_ID",
		"NAIS_SERVICE_ACCOUNT_TOKEN_PATH",
	}
	m := map[string]string{}

	for _, v := range requiredVars {
		value := os.Getenv(v)
		if value == "" {
			return nil, fmt.Errorf("required env var %s is not set", v)
		}
		m[v] = value
	}
	conf := &config{
		AppPrivateKeyPem:   m["GITHUB_APP_PRIVATE_KEY"],
		AppClientID:        m["GITHUB_APP_CLIENT_ID"],
		AppInstallationID:  m["GITHUB_APP_INSTALLATION_ID"],
		NaisApiKeyLocation: m["NAIS_SERVICE_ACCOUNT_TOKEN_PATH"],
		GitHubAPIURL:       strings.TrimRight(envOrDefault("GITHUB_API_URL", "https://api.github.com"), "/"),
		NaisAPIURL:         envOrDefault("NAIS_API_URL", "https://console.nav.cloud.nais.io/graphql"),
		TeamkatalogenURL:   strings.TrimRight(envOrDefault("TEAMKATALOGEN_URL", "http://team-catalog-backend.org"), "/"),
	}
	gitHubTeamsToSkip := os.Getenv("GITHUB_TEAMS_TO_SKIP")
	if gitHubTeamsToSkip != "" {
		conf.GitHubTeamsToSkip = strings.Split(gitHubTeamsToSkip, ",")
	}
	return conf, nil
}

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
