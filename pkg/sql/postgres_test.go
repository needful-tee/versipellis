package sql

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"needful-t.ee/versipellis/pkg/config"
	"needful-t.ee/versipellis/pkg/dest"
)

func TestCollectorConnectToPostgres(t *testing.T) {
	t.Parallel()

	// Pgxpool can parse the DSN below just fine, but we force ping failure by canceling the context.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	tests := []struct {
		name    string
		coll    *Collector
		ctx     context.Context //nolint:containedctx // Purely for test coverage purposes.
		wantErr bool
	}{
		{
			name:    "already_using_pg",
			coll:    &Collector{usingPG: true},
			ctx:     t.Context(),
			wantErr: false,
		},
		{
			name:    "invalid_dsn",
			coll:    &Collector{conn: "://invalid-dsn"},
			ctx:     t.Context(),
			wantErr: true,
		},
		{
			name:    "unreachable_host",
			coll:    &Collector{conn: "postgres://127.0.0.1:1/dbname"},
			ctx:     ctx,
			wantErr: true,
		},
		{
			name:    "pool_already_set",
			coll:    &Collector{pgPool: new(fakePGPool)},
			ctx:     t.Context(),
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if err := tt.coll.connectToPostgres(tt.ctx); (err != nil) != tt.wantErr {
				t.Errorf("Collector.connectToPostgres() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && !tt.coll.usingPG {
				t.Error("Collector.connectToPostgres() usingPG = false, want true")
			}
		})
	}
}

func TestCollectorConnectToPostgresConnStrings(t *testing.T) {
	t.Parallel()

	// A canceled context makes the ping fail before dialing, so a parsed connection string fails with
	// [context.Canceled], one that pgx can't parse fails with [pgconn.ParseConfigError], and an invalid
	// Redshift URI is rejected before reaching pgx, so it fails with neither.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	tests := []struct {
		name        string
		conn        string
		wantParse   bool // Whether pgx should fail to parse the connection string.
		wantInvalid bool // Whether the connection string should be rejected before reaching pgx.
	}{
		{
			name: "postgres_url",
			conn: "postgres://user@127.0.0.1:1/dbname",
		},
		{
			name: "postgresql_url",
			conn: "postgresql://user@127.0.0.1:1/dbname",
		},
		{
			// Without query parameters: pgx parses any non-postgres URL that contains "=" as
			// keyword/value pairs, so it wouldn't fail to parse even without the scheme rewrite.
			name: "redshift_url",
			conn: "redshift://user@127.0.0.1:1/dev",
		},
		{
			name: "redshift_jdbc_url",
			conn: "jdbc:redshift://user@127.0.0.1:1/dev",
		},
		{
			// An unescaped "%" is an invalid URL, which must not be parsed as keyword/value pairs instead.
			name:      "redshift_invalid_url",
			conn:      "redshift://user:p%w@127.0.0.1:1/dev?sslmode=disable",
			wantParse: true,
		},
		{
			// Must not be parsed as keyword/value pairs either (it contains "=").
			name:        "redshift_unsupported_jdbc_scheme",
			conn:        "jdbc:redshift:iam://127.0.0.1:1/dev;UID=user",
			wantInvalid: true,
		},
		{
			// Invalid parameters must be reported, not dropped.
			name:      "redshift_invalid_parameter",
			conn:      "redshift://user@127.0.0.1:1/dev?application_name=%zz&sslmode=disable",
			wantParse: true,
		},
		{
			name:      "redshift_invalid_parameter_value",
			conn:      "redshift://user@127.0.0.1:1/dev?connect_timeout=never&sslmode=disable",
			wantParse: true,
		},
		{
			name: "keyword_value",
			conn: "host=127.0.0.1 port=1 user=user dbname=dev",
		},
		{
			name:      "unsupported_scheme",
			conn:      "mysql://user@127.0.0.1:1/dbname",
			wantParse: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := &Collector{conn: tt.conn}
			err := c.connectToPostgres(ctx)
			if err == nil {
				t.Fatal("Collector.connectToPostgres() error = nil, want an error")
			}

			_, isParseErr := errors.AsType[*pgconn.ParseConfigError](err)
			if isParseErr != tt.wantParse {
				t.Errorf("Collector.connectToPostgres() error = %v, want parse error: %v", err, tt.wantParse)
			}
			if isPingErr := errors.Is(err, context.Canceled); isPingErr != (!tt.wantParse && !tt.wantInvalid) {
				t.Errorf("Collector.connectToPostgres() error = %v, want ping error: %v", err, !isPingErr)
			}
			if c.usingPG || c.pgPool != nil {
				t.Error("Collector.connectToPostgres() kept a pool after failing")
			}
		})
	}
}

func TestRedshiftURI(t *testing.T) {
	t.Parallel()

	type want struct {
		host, db, user, pass, app string
		port                      uint16
		fallbackHosts             []string
	}

	tests := []struct {
		name string
		conn string
		want want
	}{
		{
			name: "postgres_url_keeps_default_port",
			conn: "postgres://usr@pg.example.com/db?sslmode=disable",
			want: want{host: "pg.example.com", port: 5432, db: "db", user: "usr"},
		},
		{
			name: "redshift_default_port",
			//gosec:disable G101 // Unit test.
			conn: "redshift://usr:pwd@rs.example.com/dev?sslmode=disable&application_name=versi",
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr", pass: "pwd", app: "versi"},
		},
		{
			name: "redshift_explicit_port",
			conn: "redshift://usr@rs.example.com:5440/dev?sslmode=disable",
			want: want{host: "rs.example.com", port: 5440, db: "dev", user: "usr"},
		},
		{
			name: "redshift_without_database_or_params",
			conn: "redshift://usr@rs.example.com",
			want: want{host: "rs.example.com", port: 5439, db: "", user: "usr"},
		},
		{
			name: "redshift_ipv6_explicit_port",
			conn: "redshift://usr@[::1]:5440/dev?sslmode=disable",
			want: want{host: "::1", port: 5440, db: "dev", user: "usr"},
		},
		{
			name: "redshift_multiple_hosts",
			conn: "redshift://usr@rs1.example.com,rs2.example.com:5440/dev?sslmode=disable",
			want: want{
				host: "rs1.example.com", port: 5439, db: "dev", user: "usr",
				fallbackHosts: []string{"rs2.example.com:5440"},
			},
		},
		{
			name: "jdbc_question_mark_and_ampersand",
			conn: "jdbc:redshift://usr@rs.example.com:5440/dev?sslmode=disable&application_name=versi",
			want: want{host: "rs.example.com", port: 5440, db: "dev", user: "usr", app: "versi"},
		},
		{
			name: "jdbc_semicolons",
			conn: "jdbc:redshift://usr@rs.example.com/dev;sslmode=disable;application_name=versi",
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr", app: "versi"},
		},
		{
			name: "jdbc_semicolon_after_question_mark",
			conn: "jdbc:redshift://usr@rs.example.com/dev?sslmode=disable;application_name=versi",
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr", app: "versi"},
		},
		{
			name: "redshift_ipv6_default_port",
			conn: "redshift://usr@[::1]/dev?sslmode=disable",
			want: want{host: "::1", port: 5439, db: "dev", user: "usr"},
		},
		{
			name: "jdbc_semicolons_without_database",
			conn: "jdbc:redshift://usr@rs.example.com;sslmode=disable;application_name=100%25",
			want: want{host: "rs.example.com", port: 5439, db: "", user: "usr", app: "100%"},
		},
		{
			name: "jdbc_semicolons_after_port",
			conn: "jdbc:redshift://rs.example.com:5440;UID=usr;PWD=p%3Aw;sslmode=disable",
			want: want{host: "rs.example.com", port: 5440, db: "", user: "usr", pass: "p:w"},
		},
		{
			name: "jdbc_semicolons_after_ipv6_host",
			conn: "jdbc:redshift://[::1];UID=usr;sslmode=disable",
			want: want{host: "::1", port: 5439, db: "", user: "usr"},
		},
		{
			name: "jdbc_semicolons_after_ipv6_host_and_port",
			conn: "jdbc:redshift://[::1]:5440;UID=usr;sslmode=disable",
			want: want{host: "::1", port: 5440, db: "", user: "usr"},
		},
		{
			name: "redshift_numeric_host",
			conn: "redshift://usr@2130706433/dev?sslmode=disable",
			want: want{host: "2130706433", port: 5439, db: "dev", user: "usr"},
		},
		{
			name: "port_parameters_override_default_port",
			conn: "redshift://usr@rs1.example.com,rs2.example.com/dev?sslmode=disable&port=5440%2C5441",
			want: want{
				host: "rs1.example.com", port: 5440, db: "dev", user: "usr",
				fallbackHosts: []string{"rs2.example.com:5441"},
			},
		},
		{
			name: "port_parameter_instead_of_default_port",
			conn: "jdbc:redshift://usr@rs.example.com/dev;port=5440;sslmode=disable",
			want: want{host: "rs.example.com", port: 5440, db: "dev", user: "usr"},
		},
		{
			name: "escaped_parameter_values_decoded_once",
			conn: "jdbc:redshift://usr@rs.example.com/dev;sslmode=disable;application_name=100%25%2520",
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr", app: "100%%20"},
		},
		{
			name: "escaped_semicolon_in_database",
			conn: "redshift://usr@rs.example.com/de%3Bv;sslmode=disable",
			want: want{host: "rs.example.com", port: 5439, db: "de;v", user: "usr"},
		},
		{
			name: "escaped_semicolon_in_password",
			conn: "redshift://usr:p%3Bw@rs.example.com/dev;sslmode=disable", //gosec:disable G101 // Unit test.
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr", pass: "p;w"},
		},
		{
			// The JDBC driver has no user info, so only parameters may follow the first ";".
			name: "at_sign_and_slash_in_host_parameter",
			conn: "jdbc:redshift://rs.example.com:5440;UID=usr;PWD=p@w/x;sslmode=disable",
			want: want{host: "rs.example.com", port: 5440, db: "", user: "usr", pass: "p@w/x"},
		},
		{
			name: "at_sign_and_slash_in_path_parameter",
			conn: "jdbc:redshift://rs.example.com/dev;UID=usr;PWD=p@w/x;sslmode=disable",
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr", pass: "p@w/x"},
		},
		{
			name: "at_sign_and_slash_in_query_parameter",
			conn: "jdbc:redshift://rs.example.com/dev?UID=usr&PWD=p@w/x&sslmode=disable",
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr", pass: "p@w/x"},
		},
		{
			// Without a "/" before the parameters, pgx would end the user info at this "@".
			name: "at_sign_and_slash_in_query_parameter_without_database",
			conn: "jdbc:redshift://rs.example.com:5440?UID=usr&PWD=p@w/x&sslmode=disable",
			want: want{host: "rs.example.com", port: 5440, db: "", user: "usr", pass: "p@w/x"},
		},
		{
			name: "multiple_hosts_with_port_on_first_host",
			conn: "redshift://usr@rs1.example.com:5440,rs2.example.com/dev?sslmode=disable",
			want: want{
				host: "rs1.example.com", port: 5440, db: "dev", user: "usr",
				fallbackHosts: []string{"rs2.example.com:5439"},
			},
		},
		{
			name: "multiple_ipv6_hosts",
			conn: "redshift://usr@[::1],[::2]:5441/dev?sslmode=disable",
			want: want{host: "::1", port: 5439, db: "dev", user: "usr", fallbackHosts: []string{"[::2]:5441"}},
		},
		{
			name: "empty_port",
			conn: "redshift://usr@rs.example.com:/dev?sslmode=disable",
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr"},
		},
		{
			name: "case_insensitive_scheme",
			conn: "JDBC:Redshift://rs.example.com/dev;UID=usr;sslmode=disable",
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr"},
		},
		{
			// Characters that are invalid in URL paths must not cause the escaped ";" to be decoded.
			name: "escaped_semicolon_with_other_special_characters",
			conn: "jdbc:redshift://rs.example.com/dev;ApplicationName=a^b;UID=usr;PWD=p%3Bw#1;sslmode=disable",
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr", pass: "p;w#1", app: "a^b"},
		},
		{
			name: "escaped_separators_in_parameter_value",
			conn: "jdbc:redshift://rs.example.com/dev;UID=usr;PWD=p%26ssl%3Dfalse%3Bx;sslmode=disable",
			//gosec:disable G101 // Unit test.
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr", pass: "p&ssl=false;x"},
		},
		{
			// The JDBC driver ends parameter names at the first "=" (e.g., Base64 passwords).
			name: "equals_signs_in_parameter_value",
			conn: "jdbc:redshift://rs.example.com/dev;UID=usr;PWD=abc==;sslmode=disable",
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr", pass: "abc=="},
		},
		{
			// Unlike the JDBC driver, which decodes it as a space.
			name: "plus_sign_in_parameter_value_is_literal",
			conn: "jdbc:redshift://rs.example.com/dev;UID=usr;PWD=p+w;sslmode=disable",
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr", pass: "p+w"},
		},
		{
			name: "escaped_at_sign_in_database",
			conn: "jdbc:redshift://rs.example.com/dev%40x;UID=usr;sslmode=disable",
			want: want{host: "rs.example.com", port: 5439, db: "dev@x", user: "usr"},
		},
		{
			name: "escaped_slash_in_password",
			conn: "redshift://usr:12%2Fw@rs.example.com/dev?sslmode=disable", //gosec:disable G101 // Unit test.
			want: want{host: "rs.example.com", port: 5439, db: "dev", user: "usr", pass: "12/w"},
		},
		{
			name: "escaped_at_sign_in_host_parameter",
			conn: "jdbc:redshift://rs.example.com;UID=usr;PWD=p%40w;sslmode=disable",
			want: want{host: "rs.example.com", port: 5439, db: "", user: "usr", pass: "p@w"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := parseRedshiftURI(tt.conn)
			if err != nil {
				t.Fatalf("parseRedshiftURI() error: %v", err)
			}

			var fallbackHosts []string
			for _, fb := range cfg.Fallbacks {
				if fb.Host == cfg.Host && fb.Port == cfg.Port {
					continue // Same host without TLS (the default "sslmode" is "prefer").
				}
				fallbackHosts = append(fallbackHosts, net.JoinHostPort(fb.Host, strconv.Itoa(int(fb.Port))))
			}
			got := want{
				host: cfg.Host, port: cfg.Port, db: cfg.Database, user: cfg.User, pass: cfg.Password,
				app: cfg.RuntimeParams["application_name"], fallbackHosts: fallbackHosts,
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("redshiftURI(%q) parsed as %+v, want %+v", tt.conn, got, tt.want)
			}
			if cfg.TLSConfig != nil && strings.Contains(tt.conn, "sslmode=disable") {
				t.Error("sslmode=disable parameter was lost")
			}
		})
	}
}

func TestRedshiftURIParams(t *testing.T) {
	t.Parallel()

	type want struct {
		user, pass, app string
		port            uint16
		tls, verify     bool
		plaintext       bool // Whether an unencrypted connection may be attempted.
	}

	const prefix = "jdbc:redshift://rs.example.com/dev"

	tests := []struct {
		name string
		conn string
		want want
	}{
		{
			name: "jdbc_names",
			conn: prefix + ";UID=usr;PWD=p%20w;ApplicationName=versi;ssl=false",
			want: want{user: "usr", pass: "p w", app: "versi", port: 5439, plaintext: true},
		},
		{
			name: "jdbc_names_are_case_insensitive",
			conn: prefix + "?uid=usr&Pwd=pwd&APPLICATIONNAME=versi&SSL=FALSE&PORT=5440",
			want: want{user: "usr", pass: "pwd", app: "versi", port: 5440, plaintext: true},
		},
		{
			name: "postgres_names",
			conn: prefix + "?user=usr&password=pwd&application_name=versi&sslmode=disable",
			want: want{user: "usr", pass: "pwd", app: "versi", port: 5439, plaintext: true},
		},
		{
			name: "parameters_override_userinfo",
			conn: "redshift://other:other@rs.example.com/dev;UID=usr;PWD=pwd;ssl=false",
			want: want{user: "usr", pass: "pwd", port: 5439, plaintext: true},
		},
		{
			// Like the JDBC driver, unlike PostgreSQL's default ("prefer"): no unverified or unencrypted connections.
			name: "default_verifies_server",
			conn: prefix + ";UID=usr",
			want: want{user: "usr", port: 5439, tls: true, verify: true},
		},
		{
			name: "default_verifies_server_without_parameters",
			conn: "redshift://usr@rs.example.com/dev",
			want: want{user: "usr", port: 5439, tls: true, verify: true},
		},
		{
			name: "ssl_true_verifies_server",
			conn: prefix + ";UID=usr;ssl=true",
			want: want{user: "usr", port: 5439, tls: true, verify: true},
		},
		{
			name: "sslmode_overrides_ssl_true",
			conn: prefix + ";UID=usr;ssl=true;SSLMode=require",
			want: want{user: "usr", port: 5439, tls: true},
		},
		{
			name: "sslmode_overrides_ssl_false",
			conn: prefix + ";UID=usr;sslmode=require;ssl=false",
			want: want{user: "usr", port: 5439, tls: true},
		},
		{
			// Not "prefer", which is what pgx makes of an empty "sslmode".
			name: "empty_sslmode_is_ignored",
			conn: prefix + ";UID=usr;sslmode=",
			want: want{user: "usr", port: 5439, tls: true, verify: true},
		},
		{
			name: "empty_sslmode_does_not_override_ssl_false",
			conn: prefix + "?UID=usr&ssl=false&sslmode=",
			want: want{user: "usr", port: 5439, plaintext: true},
		},
		{
			// As in the JDBC driver, "&" and ";" are interchangeable.
			name: "ampersand_between_semicolon_parameters",
			conn: prefix + ";UID=usr;PWD=p&ssl=false",
			want: want{user: "usr", pass: "p", port: 5439, plaintext: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := parseRedshiftURI(tt.conn)
			if err != nil {
				t.Fatalf("parseRedshiftURI() error: %v", err)
			}

			got := want{
				user: cfg.User, pass: cfg.Password, app: cfg.RuntimeParams["application_name"], port: cfg.Port,
				tls: cfg.TLSConfig != nil, verify: cfg.TLSConfig != nil && !cfg.TLSConfig.InsecureSkipVerify,
				plaintext: cfg.TLSConfig == nil,
			}
			for _, fb := range cfg.Fallbacks {
				got.plaintext = got.plaintext || fb.TLSConfig == nil
			}
			if got != tt.want {
				t.Errorf("redshiftURI(%q) parsed as %+v, want %+v", tt.conn, got, tt.want)
			}
			// Untranslated parameters are sent to the server, which rejects unrecognized ones.
			delete(cfg.RuntimeParams, "application_name")
			if len(cfg.RuntimeParams) > 0 {
				t.Errorf("redshiftURI(%q) left untranslated parameters: %v", tt.conn, cfg.RuntimeParams)
			}

			// With duplicate parameters, the result would depend on which one pgx picks.
			uri, err := redshiftURI(tt.conn)
			if err != nil {
				t.Fatalf("redshiftURI() error: %v", err)
			}
			if n := strings.Count(uri, "sslmode="); n > 1 {
				t.Errorf("redshiftURI(%q) has %d sslmode parameters, want at most 1", tt.conn, n)
			}
		})
	}
}

// URIs that pgx would misparse (e.g., as keyword/value pairs, or with a different
// host), instead of rejecting them, are rejected before they reach it.
func TestRedshiftURIRejectsInvalidURIs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		conn string
	}{
		{
			name: "jdbc_iam_scheme",
			conn: "jdbc:redshift:iam://rs.example.com:5439/dev;UID=usr",
		},
		{
			name: "jdbc_iam_scheme_case_insensitive",
			conn: "JDBC:Redshift:IAM://rs.example.com:5439/dev;UID=usr",
		},
		{
			name: "jdbc_postgresql_scheme",
			conn: "jdbc:postgresql://pg.example.com/db?user=usr",
		},
		{
			name: "no_host",
			conn: "redshift:///dev?sslmode=disable",
		},
		{
			name: "no_host_before_parameters",
			conn: "jdbc:redshift://;UID=usr;sslmode=disable",
		},
		{
			name: "empty_host_in_list",
			conn: "redshift://usr@rs1.example.com,/dev?sslmode=disable",
		},
		{
			name: "non_numeric_port",
			conn: "redshift://usr@rs.example.com:54a0/dev?sslmode=disable",
		},
		{
			// Must not be parsed as the host "usr" with the port "p".
			name: "slash_in_password",
			conn: "redshift://usr:p/w@rs.example.com/dev?sslmode=disable", //gosec:disable G101 // Unit test.
		},
		{
			// Must not be parsed as the host "usr" with the database "w@rs.example.com/dev".
			name: "slash_at_start_of_password",
			conn: "redshift://usr:/w@rs.example.com/dev?sslmode=disable", //gosec:disable G101 // Unit test.
		},
		{
			// Must not be parsed as the host "usr" with the port 12.
			name: "slash_after_digits_in_password",
			conn: "redshift://usr:12/w@rs.example.com/dev?sslmode=disable", //gosec:disable G101 // Unit test.
		},
		{
			name: "slash_in_user",
			conn: "redshift://us/r@rs.example.com/dev?sslmode=disable",
		},
		{
			name: "at_sign_in_database",
			conn: "jdbc:redshift://rs.example.com/dev@x;UID=usr;sslmode=disable",
		},
		{
			// Must not be parsed as the host "w@rs.example.com".
			name: "at_sign_in_password",
			conn: "redshift://usr:p@w@rs.example.com/dev?sslmode=disable", //gosec:disable G101 // Unit test.
		},
		{
			// Must not be parsed as the host "us" with the parameter "r@rs.example.com/dev?sslmode".
			name: "semicolon_in_user",
			conn: "redshift://us;r@rs.example.com/dev?sslmode=disable",
		},
		{
			name: "question_mark_in_user",
			conn: "redshift://us?r@rs.example.com/dev?sslmode=disable",
		},
		{
			name: "parameter_without_value_separator",
			conn: "jdbc:redshift://rs.example.com/dev;UID=usr;sslmode=disable;ssl",
		},
		{
			name: "parameter_without_name",
			conn: "jdbc:redshift://rs.example.com/dev;UID=usr;sslmode=disable;=x",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if uri, err := redshiftURI(tt.conn); err == nil {
				t.Errorf("redshiftURI(%q) = %q, want an error", tt.conn, uri)
			}
		})
	}
}

// Characters that should have been URL-encoded are rejected, by [redshiftURI] or by pgx, never guessed.
func TestRedshiftURIRejectsUnescapedCharacters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		conn string
	}{
		{
			name: "semicolon_in_password",
			conn: "redshift://usr:p;w@rs.example.com/dev?sslmode=disable",
		},
		{
			// Must not be parsed as the host "us" with the parameter "r@rs.example.com".
			name: "semicolon_in_user",
			conn: "redshift://us;r@rs.example.com/dev?sslmode=disable",
		},
		{
			name: "percent_in_password",
			conn: "redshift://usr:50%off@rs.example.com/dev?sslmode=disable", //gosec:disable G101 // Unit test.
		},
		{
			name: "percent_in_host_parameter",
			conn: "jdbc:redshift://rs.example.com;UID=usr;PWD=50%off;sslmode=disable",
		},
		{
			name: "percent_in_path_parameter",
			conn: "jdbc:redshift://rs.example.com/dev;UID=usr;PWD=50%off;sslmode=disable",
		},
		{
			name: "percent_in_query_parameter",
			conn: "jdbc:redshift://rs.example.com/dev?UID=usr&PWD=50%off&sslmode=disable",
		},
		{
			name: "trailing_percent_in_host_parameter",
			conn: "jdbc:redshift://rs.example.com;UID=usr;sslmode=disable;PWD=50%",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if cfg, err := parseRedshiftURI(tt.conn); err == nil {
				t.Errorf("parseRedshiftURI(%q) = host %q, user %q, want an error", tt.conn, cfg.Host, cfg.User)
			}
		})
	}
}

func TestRedshiftURIRedactsPasswordInErrors(t *testing.T) {
	t.Parallel()

	const secret = "s3cr3t-value"

	tests := []struct {
		name string
		conn string
	}{
		{
			name: "invalid_uri",
			conn: "jdbc:redshift://rs.example.com/dev;UID=usr;PWD=" + secret + ";ssl=%zz",
		},
		{
			name: "invalid_uri_with_userinfo",
			conn: "redshift://usr:" + secret + "@rs.example.com/dev;ssl=%zz",
		},
		{
			name: "invalid_parameter_value",
			conn: "jdbc:redshift://rs.example.com/dev;UID=usr;PWD=" + secret + ";connect_timeout=never",
		},
		{
			// URL parsing errors quote invalid escapes and ports, i.e. parts of the password.
			name: "invalid_escape_in_userinfo",
			conn: "redshift://usr:%" + secret + "@rs.example.com/dev",
		},
		{
			name: "invalid_escape_in_path_parameter",
			conn: "jdbc:redshift://rs.example.com/dev;UID=usr;PWD=%" + secret,
		},
		{
			name: "invalid_escape_in_host_parameter",
			conn: "jdbc:redshift://rs.example.com:5439;UID=usr;PWD=%" + secret,
		},
		{
			name: "invalid_escape_in_query_parameter",
			conn: "jdbc:redshift://rs.example.com/dev?UID=usr&PWD=%" + secret,
		},
		{
			// The first ";" ends the host, so the rest (with the password) is an invalid parameter.
			name: "unescaped_semicolon_in_user",
			conn: "redshift://us;r:" + secret + "@rs.example.com/dev?sslmode=disable",
		},
		{
			name: "unescaped_slash_in_password",
			conn: "redshift://usr:" + secret + "/x@rs.example.com/dev?sslmode=disable",
		},
		{
			// Digits before the "/" are a valid port, so the rest must not become the database name.
			name: "unescaped_slash_after_digits_in_password",
			conn: "redshift://usr:12/" + secret + "@rs.example.com/dev?sslmode=disable",
		},
		{
			name: "unescaped_question_mark_in_password",
			conn: "redshift://usr:" + secret + "?x=y@rs.example.com/dev",
		},
		{
			// Must not be parsed as keyword/value pairs: pgx doesn't redact "PWD" in them.
			name: "unsupported_jdbc_scheme",
			conn: "jdbc:redshift:iam://rs.example.com:5439/dev;UID=usr;PWD=" + secret + " x",
		},
		{
			name: "invalid_parameter_escaping",
			conn: "jdbc:redshift://rs.example.com/dev?UID=usr&PWD=" + secret + "&ApplicationName=%zz",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := parseRedshiftURI(tt.conn)
			if err == nil {
				t.Fatal("parseRedshiftURI() error = nil, want an error")
			}
			// Not even partially: e.g., an invalid escape is quoted with the 2 characters that follow the "%".
			if strings.Contains(err.Error(), secret[:2]) {
				t.Errorf("parseRedshiftURI() error exposes the password: %v", err)
			}
		})
	}
}

// parseRedshiftURI returns the configuration that pgx gets from the given connection string.
func parseRedshiftURI(conn string) (*pgconn.Config, error) {
	uri, err := redshiftURI(conn)
	if err != nil {
		return nil, err
	}
	return pgconn.ParseConfig(uri) //nolint:wrapcheck // Test helper, callers check the error as-is.
}

func TestRedshiftURIUnchanged(t *testing.T) {
	t.Parallel()

	tests := []string{
		"",
		"postgres://usr@pg.example.com/db;x",
		"postgresql://usr@pg.example.com/db",
		"host=rs.example.com user=usr dbname=dev",
		"host=rs.example.com options=redshift://x;y",
		"host=rs.example.com user=usr password=jdbc:redshift://x",
	}
	for _, conn := range tests {
		if got, err := redshiftURI(conn); err != nil || got != conn {
			t.Errorf("redshiftURI(%q) = %q, %v, want it unchanged", conn, got, err)
		}
	}
}

func TestCollectorStartPostgres(t *testing.T) {
	t.Parallel()

	base, err := config.NewBaseCollector(
		map[string]any{"type": config.CollectorTypeSQL, "schedule": "@once"},
		"TestCollectorStartPostgres", map[string]config.Sender{"": dest.Discard},
	)
	if err != nil {
		t.Fatalf("config.NewBaseCollector() error: %v", err)
	}

	c, err := NewCollector(base, map[string]any{
		"type":       DriverTypePostgres,
		"connection": "postgres://localhost:5432/dbname",
		"query":      "SELECT 1",
	})
	if err != nil {
		t.Fatalf("NewCollector() error: %v", err)
	}

	c.pgPool = &fakePGPool{cols: []string{"1"}, rows: [][]any{{1}}}

	if ok := c.Start(t.Context()); !ok {
		t.Fatal("Collector.Start() failed")
	}

	<-c.Done() // Wait for the collector's goroutine to finish its work.
}

func TestCollectorExecutePostgresQuery(t *testing.T) {
	t.Parallel()

	senders := map[string]config.Sender{"": dest.Discard}
	base, err := config.NewBaseCollector(map[string]any{"type": config.CollectorTypeSQL, "schedule": "@once"}, "", senders)
	if err != nil {
		t.Fatalf("config.NewBaseCollector() error: %v", err)
	}

	c, err := NewCollector(base, map[string]any{
		"type":       DriverTypePostgres,
		"connection": "postgres://localhost:5432/dbname",
		"query":      "SELECT 1",
	})
	if err != nil {
		t.Fatalf("NewCollector() error: %v", err)
	}

	c.pgPool = &fakePGPool{cols: []string{"1"}, rows: [][]any{{1}}}
	c.usingPG = true

	if !c.executeQuery(t.Context()) {
		t.Error("Collector.executeQuery() = false, want true")
	}
	if c.prevStart.IsZero() || c.prevEnd.IsZero() {
		t.Error("Collector.executeQuery() did not update the checkpoint on success")
	}
}

func TestCollectorExecutePostgresQueryOutcomes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		pool           fakePGPool
		wantOK         bool
		wantCheckpoint bool
		wantCommits    int
	}{
		{
			name:           "success",
			pool:           fakePGPool{cols: []string{"col"}, rows: [][]any{{1}}},
			wantOK:         true,
			wantCheckpoint: true,
			wantCommits:    1,
		},
		{
			name:           "commit_error",
			pool:           fakePGPool{cols: []string{"col"}, rows: [][]any{{1}}, commitErr: errors.New("commit error")},
			wantOK:         false,
			wantCheckpoint: true,
		},
		{
			name:   "begin_tx_error",
			pool:   fakePGPool{beginErr: errors.New("begin tx error")},
			wantOK: false,
		},
		{
			name:   "query_error",
			pool:   fakePGPool{queryErr: errors.New("query error")},
			wantOK: false,
		},
		{
			name:           "timestamp_checkpoint_after_partial_success",
			pool:           fakePGPool{cols: []string{"col"}, rows: [][]any{{1}}, finalErr: errors.New("final error")},
			wantOK:         false,
			wantCheckpoint: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			coll := &Collector{
				Send:    dest.Discard.Send,
				driver:  DriverTypePostgres,
				query:   "SELECT 1",
				pgPool:  &tt.pool,
				usingPG: true,
				batch:   newTestBatcher(t, dest.Discard.Send),
			}
			if ok := coll.executeQuery(t.Context()); ok != tt.wantOK {
				t.Errorf("Collector.executeQuery() = %v, want %v", ok, tt.wantOK)
			}
			if gotCheckpoint := !coll.prevStart.IsZero(); gotCheckpoint != tt.wantCheckpoint {
				t.Errorf("Collector.executeQuery() checkpoint updated = %v, want %v", gotCheckpoint, tt.wantCheckpoint)
			}
			if tt.pool.commits != tt.wantCommits {
				t.Errorf("Collector.executeQuery() commits = %d, want %d", tt.pool.commits, tt.wantCommits)
			}
		})
	}
}

func TestCollectorProcessPostgresResults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		noRows   bool
		wantRows []map[string]any
	}{
		{
			name:     "no_rows",
			noRows:   true,
			wantRows: nil,
		},
		{
			name:   "with_rows_and_sender",
			noRows: false,
			wantRows: []map[string]any{
				{"id": 1, "name": "Alice"},
				{"id": 2, "name": "Bob"},
				{"id": 3, "name": "Carol"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rows := &fakePGRows{cols: []string{"id", "name"}, index: -1}
			if !tt.noRows {
				rows.rows = [][]any{
					{1, "Alice"},
					{2, "Bob"},
					{3, "Carol"},
				}
			}

			batch, sent := newRecordingBatcher(t)
			coll := &Collector{batch: batch}
			gotRows, err := coll.processPostgresResults(t.Context(), rows)
			if err != nil {
				t.Errorf("Collector.processPostgresResults() error = %v", err)
			}
			if gotRows != len(tt.wantRows) {
				t.Errorf("Collector.processPostgresResults() row count = %d, want %d", gotRows, len(tt.wantRows))
			}
			if !reflect.DeepEqual(sent(), tt.wantRows) {
				t.Errorf("Collector.processPostgresResults() sent rows = %+v, want %+v", sent(), tt.wantRows)
			}
		})
	}
}

func TestCollectorProcessPostgresResultsErrors(t *testing.T) {
	t.Parallel()

	doaCtx, cancel := context.WithCancel(t.Context())
	cancel()

	tests := []struct {
		name string
		ctx  context.Context //nolint:containedctx // For unit test case.
		rows *fakePGRows
	}{
		{
			name: "scan_error",
			ctx:  t.Context(),
			rows: &fakePGRows{
				cols:    []string{"col"},
				rows:    [][]any{{1}},
				index:   -1,
				scanErr: errors.New("scan error"),
			},
		},
		{
			name: "final_error",
			ctx:  t.Context(),
			rows: &fakePGRows{
				cols:     []string{"col"},
				rows:     [][]any{{1}},
				index:    -1,
				finalErr: errors.New("final error"),
			},
		},
		{
			name: "context_canceled",
			ctx:  doaCtx,
			rows: &fakePGRows{
				cols:  []string{"col"},
				rows:  [][]any{{1}},
				index: -1,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			coll := &Collector{batch: newTestBatcher(t, dest.Discard.Send)}
			if _, err := coll.processPostgresResults(tt.ctx, tt.rows); err == nil {
				t.Errorf("Collector.processPostgresResults() error = nil, wantErr = true")
			}
		})
	}
}

// Simple replacement of [pgxpool.Pool].
type fakePGPool struct {
	cols []string
	rows [][]any

	beginErr  error
	queryErr  error
	commitErr error
	finalErr  error

	commits int
}

func (p *fakePGPool) Close() {}

func (p *fakePGPool) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	if p.beginErr != nil {
		return nil, p.beginErr
	}
	return &fakePGTx{pool: p, cols: p.cols, rows: p.rows, queryErr: p.queryErr, commitErr: p.commitErr, finalErr: p.finalErr}, nil
}

// Simple implementation of the [pgx.Tx] interface.
type fakePGTx struct {
	pool *fakePGPool // Counts commits, if it's non-nil.

	cols []string
	rows [][]any

	queryErr  error
	commitErr error
	finalErr  error
}

// Begin starts a pseudo nested transaction.
func (t *fakePGTx) Begin(context.Context) (pgx.Tx, error) {
	return &fakePGTx{cols: t.cols, rows: t.rows}, nil
}

// Commit commits the transaction if this is a real transaction or releases the savepoint if this is a pseudo nested
// transaction. Commit will return an error where [errors.Is]([pgx.ErrTxClosed]) is true if the Tx is already closed,
// but is otherwise safe to call multiple times. If the commit fails with a rollback status (e.g., the transaction was
// already in a broken state) then an error where [errors.Is]([pgx.ErrTxCommitRollback]) is true will be returned.
func (t *fakePGTx) Commit(context.Context) error {
	if t.commitErr != nil {
		return t.commitErr
	}
	if t.pool != nil {
		t.pool.commits++
	}
	return nil
}

// Rollback rolls back the transaction if this is a real transaction or rolls back to the savepoint if
// this is a pseudo nested transaction. Rollback will return an error where [errors.Is]([pgx.ErrTxClosed])
// is true if the Tx is already closed, but is otherwise safe to call multiple times. Hence, a defer
// [pgx.Tx.Rollback] is safe even if [pgx.Tx.Commit] will be called first in a non-error condition.
// Any other failure of a real transaction will result in the connection being closed.
func (t *fakePGTx) Rollback(context.Context) error {
	return nil
}

// Query executes a query against the database and returns the resulting rows.
func (t *fakePGTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	if t.queryErr != nil {
		return nil, t.queryErr
	}
	return &fakePGRows{cols: t.cols, rows: t.rows, index: -1, finalErr: t.finalErr}, nil
}

func (t *fakePGTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, errors.New("not implemented")
}

func (t *fakePGTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults {
	return nil // Not implemented.
}

func (t *fakePGTx) LargeObjects() pgx.LargeObjects {
	return pgx.LargeObjects{} // Not implemented.
}

func (t *fakePGTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	return nil, errors.New("not implemented")
}

func (t *fakePGTx) Exec(context.Context, string, ...any) (commandTag pgconn.CommandTag, err error) {
	return pgconn.CommandTag{}, errors.New("not implemented")
}

func (t *fakePGTx) QueryRow(context.Context, string, ...any) pgx.Row {
	return nil // Not implemented.
}

func (t *fakePGTx) Conn() *pgx.Conn {
	return nil // Not implemented.
}

// Simple implementation of the [pgx.Rows] interface.
type fakePGRows struct {
	cols  []string
	rows  [][]any
	index int

	scanErr  error
	finalErr error
}

// Close closes the rows, making the connection ready for use again.
// It is safe to call Close after rows is already closed.
func (r *fakePGRows) Close() {}

// Err returns any error that occurred while executing a query or reading its results. Err must be called after
// the Rows is closed (either by calling Close or by Next returning false) to check if the query was successful.
// If it is called before the Rows is closed it may return nil even if the query failed on the server.
func (r *fakePGRows) Err() error {
	return r.finalErr
}

// CommandTag returns the command tag from this query. It is only available after Rows is closed.
func (r *fakePGRows) CommandTag() pgconn.CommandTag {
	return pgconn.CommandTag{} // Not implemented.
}

// FieldDescriptions returns the field descriptions of the columns. It may return nil.
// In particular this can occur when there was an error executing the query.
func (r *fakePGRows) FieldDescriptions() []pgconn.FieldDescription {
	fds := make([]pgconn.FieldDescription, len(r.cols))
	for i, col := range r.cols {
		fds[i] = pgconn.FieldDescription{Name: col}
	}
	return fds
}

// Next prepares the next row for reading. It returns true if there is another row and false if no more rows are
// available or a fatal error has occurred. It automatically closes rows upon returning false (whether due to all
// rows having been read or due to an error).
//
// Callers should check [pgx.Rows.Err] after [pgx.Rows.Next] returns false to detect whether
// result-set reading ended prematurely due to an error. See [pgx.Conn.Query] for details.
//
// For simpler error handling, consider using the higher-level pgx v5 [pgx.CollectRows]
// and [pgx.ForEachRow] helpers instead.
func (r *fakePGRows) Next() bool {
	r.index++
	return r.index < len(r.rows)
}

// Scan reads the values from the current row into dest values positionally. Dests can include pointers
// to core types, values implementing the [pgx.RowScanner] interface, and nil. Nil will skip the value
// entirely. It is an error to call [pgx.Rows.Scan] without first calling [pgx.Rows.Next] and checking
// that it returned true. [pgx.Rows] is automatically closed upon error.
func (r *fakePGRows) Scan(dests ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}

	if r.index >= len(r.rows) {
		return pgx.ErrNoRows
	}

	if len(dests) == 1 {
		if rc, ok := dests[0].(pgx.RowScanner); ok {
			return rc.ScanRow(r) //nolint:wrapcheck // Fake for testing purposes, propagate the error as-is.
		}
	}

	for i := range dests {
		ptr, _ := dests[i].(*any)
		*ptr = r.rows[r.index][i]
	}
	return nil
}

// Values returns the decoded row values. As with [pgx.Rows.Scan], it is an error to call
// [pgx.Rows.Values] without first calling [pgx.Rows.Next] and checking that it returned true.
func (r *fakePGRows) Values() ([]any, error) {
	return r.rows[r.index], nil
}

// RawValues returns the unparsed bytes of the row values. The returned
// data is only valid until the next Next call or the Rows is closed.
func (r *fakePGRows) RawValues() [][]byte {
	return nil // Not implemented.
}

// Conn returns the underlying *Conn on which the query was executed. This may return nil
// if Rows did not come from a *Conn (e.g., if it was created by RowsFromResultReader).
func (r *fakePGRows) Conn() *pgx.Conn {
	return nil // Not implemented.
}

// TypeMap returns the [pgtype.Map] the values of this Rows are decoded with. It is available
// even when [Rows.Conn] is nil, such as for a Rows created by [RowsFromResultReader]. It may
// return nil if the Rows carries no values, such as one representing only an error.
func (r *fakePGRows) TypeMap() *pgtype.Map {
	return nil // Not implemented.
}
