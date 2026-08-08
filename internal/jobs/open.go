package jobs

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func normalizeDatabaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("database url is empty")
	}

	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse database url: %w", err)
	}

	query := parsed.Query()
	if sslmode := strings.ToLower(query.Get("sslmode")); sslmode == "false" || sslmode == "0" {
		query.Set("sslmode", "disable")
		parsed.RawQuery = query.Encode()
	}

	return parsed.String(), nil
}

func openDB(ctx context.Context, databaseURL string) (*sql.DB, error) {
	normalized, err := normalizeDatabaseURL(databaseURL)
	if err != nil {
		return nil, err
	}

	pgxConfig, err := pgx.ParseConfig(normalized)
	if err != nil {
		return nil, fmt.Errorf("parse pgx config: %w", err)
	}

	pgxConfig.Tracer = otelpgx.NewTracer(
		otelpgx.WithTrimSQLInSpanName(),
	)

	db := stdlib.OpenDB(*pgxConfig)
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)
	db.SetConnMaxIdleTime(1 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	return db, nil
}
