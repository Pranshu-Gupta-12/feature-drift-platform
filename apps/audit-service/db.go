package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
)

// newPool opens and pings a pool. The DSN contains the password, so it is
// never included in errors or logs; only the role and host are.
func newPool(ctx context.Context, d dbConfig) (*pgxpool.Pool, error) {
	pcfg, err := pgxpool.ParseConfig(d.dsn())
	if err != nil {
		return nil, fmt.Errorf("postgres config for role %s: invalid", d.User)
	}
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, fmt.Errorf("postgres pool for role %s: %s", d.User, errorClass(err))
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres unreachable as role %s at %s:%s/%s: %s", d.User, d.Host, d.Port, d.Database, errorClass(err))
	}
	return pool, nil
}

// errorClass returns a short, single-line description of err that is
// safe to log or store in audit_outbox.last_error: newlines removed,
// valid UTF-8, bounded length. Errors in this service never carry
// payload bytes; database and broker errors never carry credentials.
func errorClass(err error) string {
	if err == nil {
		return ""
	}
	s := strings.Join(strings.Fields(err.Error()), " ")
	s = strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", "?"), "?") // PostgreSQL TEXT rejects NUL
	if len(s) > sanitisedErrorMaxLength {
		cut := sanitisedErrorMaxLength
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "…"
	}
	return s
}

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
