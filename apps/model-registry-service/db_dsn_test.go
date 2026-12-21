package main

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// r7: credentials with URL-special characters must survive dsn() intact.
func TestDBConfig_DSNEscapesCredentials(t *testing.T) {
	c := dbConfig{Host: "db.internal", Port: "6432", User: "app@corp", Password: "p@ss:w/rd#?%&x", DBName: "fddp"}
	pc, err := pgxpool.ParseConfig(c.dsn())
	if err != nil {
		t.Fatalf("dsn() does not parse: %v", err)
	}
	cc := pc.ConnConfig
	if cc.User != c.User || cc.Password != c.Password || cc.Host != c.Host || cc.Port != 6432 || cc.Database != c.DBName {
		t.Fatalf("round trip lost a field: user=%q host=%q port=%d db=%q password-equal=%v",
			cc.User, cc.Host, cc.Port, cc.Database, cc.Password == c.Password)
	}
}
