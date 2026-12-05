package sql

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"needful-t.ee/versipellis/pkg/flow"
)

// Defines the minimal interface required for [pgxpool.Pool], for testing purposes.
type pgPool interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
	Close()
}

// Never called directly, only through [Collector.Start] when the driver is PostgreSQL-compatible.
func (c *Collector) connectToPostgres(ctx context.Context) error {
	if c.usingPG {
		return nil
	}
	if c.pgPool != nil {
		c.usingPG = true
		return nil
	}

	conn, err := redshiftURI(c.conn)
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, conn)
	if err != nil {
		return fmt.Errorf("connection error: %w", err)
	}

	pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()

	if err = pool.Ping(pingCtx); err != nil {
		pool.Close()
		return fmt.Errorf("ping error: %w", err)
	}

	c.pgPool = pool
	c.usingPG = true
	return nil
}

// redshiftURI converts "redshift://" and "jdbc:redshift://" URIs to PostgreSQL URIs, with Amazon Redshift's
// default port, and the parameters that [redshiftParams] translates. Other connection strings are returned
// as-is. The URI is split by hand because neither form is a valid RFC 3986 URI: hosts are comma-separated
// lists, and parameters may be separated by ";". Its parts stay escaped, so pgx decodes each of them exactly
// once, and reports (and redacts) invalid ones. Errors here do not include sensitive information.
func redshiftURI(conn string) (string, error) {
	scheme, suffix, _ := strings.Cut(conn, "://")
	switch scheme = strings.ToLower(scheme); {
	case scheme == "redshift" || scheme == "jdbc:redshift":
	case strings.HasPrefix(scheme, "jdbc:"):
		// E.g., "jdbc:redshift:iam://": pgx would parse it as a keyword/value string instead of rejecting it.
		return "", errors.New("unsupported JDBC URI scheme")
	default:
		return conn, nil
	}

	// As in the JDBC driver, the parameters begin at the first "?" or ";", so their values may contain "@"
	// and "/", whereas "?" and ";" and "@" in the user, the password, or the database must be URL-encoded.
	location, params := suffix, ""
	if i := strings.IndexAny(suffix, "?;"); i >= 0 {
		location, params = suffix[:i], suffix[i+1:]
	}
	authority, database, _ := strings.Cut(location, "/")
	if strings.Count(authority, "@") > 1 {
		// Otherwise pgx would end the user info at the first "@", not the last.
		return "", errors.New("invalid Redshift URI: unencoded @ in user info")
	}
	if strings.Contains(database, "@") {
		// Otherwise an unencoded "/" in the password would make the rest of it (and the hosts)
		// the database, e.g., in "user:12/34@host", and pgx quotes the database in its errors.
		return "", errors.New("invalid Redshift URI: unencoded / in user info, or unencoded @ in database")
	}

	// Add the default port to hosts that don't have one (a "port" parameter, if any, overrides all of them).
	var hosts []string
	hostsStart := strings.LastIndexByte(authority, '@') + 1
	for host := range strings.SplitSeq(authority[hostsStart:], ",") {
		// A colon after the last "]" (if any) is a port separator, otherwise it's part of an IPv6 address.
		name, port := host, ""
		if i := strings.LastIndexByte(host, ':'); i > strings.LastIndexByte(host, ']') {
			name, port = host[:i], host[i+1:]
		}
		if name == "" || strings.Trim(port, "0123456789") != "" {
			// E.g., "user:pass/word" without "@host": pgx would quote "pass" as a port.
			return "", errors.New("invalid password/host/port in Redshift URI")
		}
		if port == "" {
			port = "5439"
		}
		hosts = append(hosts, name+":"+port)
	}

	query, err := redshiftParams(params)
	if err != nil {
		return "", err
	}

	// Always with a "/", otherwise pgx would look for the end of the user info in the parameters.
	return fmt.Sprintf("postgres://%s%s/%s?%s", authority[:hostsStart], strings.Join(hosts, ","), database, query), nil
}

func isSeparator(r rune) bool {
	return r == '&' || r == ';'
}

var (
	redshiftParamName = regexp.MustCompile(`^\w+$`)

	// Lower-cased JDBC parameter names that differ from PostgreSQL's.
	redshiftParamAliases = map[string]string{
		"applicationname": "application_name",
		"pwd":             "password",
		"uid":             "user",
	}
)

// redshiftParams translates the parameters of an Amazon Redshift URI to a PostgreSQL URI query. As in the JDBC
// driver, they're separated by "&" or ";" (interchangeably), and the first "=" separates the name from the value.
// Names are lower-cased (JDBC's are case-insensitive, unlike PostgreSQL's), JDBC-specific names are replaced with
// their PostgreSQL equivalents, and "ssl=true/false" becomes "sslmode=verify-full/disable" unless "sslmode" is
// specified. Without either of them the result is "sslmode=verify-full", because the JDBC driver defaults to
// "ssl=true", whereas PostgreSQL's default ("prefer") doesn't verify the server, and falls back to an unencrypted
// connection. Values are kept as-is (still escaped). Translating "PWD" also lets pgx redact its value in errors.
func redshiftParams(rawParams string) (string, error) {
	var params []string
	hasSSLMode := false
	sslMode := "verify-full"

	for param := range strings.FieldsFuncSeq(rawParams, isSeparator) {
		key, value, found := strings.Cut(param, "=")
		if !found || !redshiftParamName.MatchString(key) {
			// Reported here because pgx would quote it or send it to the server, and it may be the rest of a
			// URI with an unencoded ";" or "?" in the user or the password (i.e. it may contain the password).
			return "", errors.New("invalid parameter in Redshift URI")
		}
		key = strings.ToLower(key)
		if alias, ok := redshiftParamAliases[key]; ok {
			key = alias
		}

		switch {
		case key == "ssl" && strings.EqualFold(value, "true"):
			sslMode = "verify-full"
			continue
		case key == "ssl" && strings.EqualFold(value, "false"):
			sslMode = "disable"
			continue
		case key == "sslmode" && value == "":
			continue // Otherwise pgx would treat it as "prefer".
		case key == "sslmode":
			hasSSLMode = true
		}

		// Values may contain "=" in the JDBC driver (e.g., Base64 passwords), but pgx rejects them unencoded.
		params = append(params, key+"="+strings.ReplaceAll(value, "=", "%3D"))
	}

	if !hasSSLMode {
		params = append(params, "sslmode="+sslMode)
	}
	return strings.Join(params, "&"), nil
}

// Never called directly, only through [Collector.executeQuery] when the driver is PostgreSQL-compatible.
// This means that these 2 functions do and return the same things, but in a different way.
func (c *Collector) executePostgresQuery(execCtx, queryCtx context.Context) bool {
	tx, err := c.pgPool.BeginTx(queryCtx, pgx.TxOptions{})
	if err != nil {
		slog.Warn("failed to begin SQL transaction", slog.Any("error", err),
			slog.String("driver", c.driver), slog.String("name", c.Name),
		)
		return false
	}
	defer func() {
		ctx, cancel := context.WithTimeout(execCtx, AbortTimeout)
		defer cancel()
		_ = tx.Rollback(ctx) // If execCtx timed out (i.e. graceful shutdown timed out), don't bother rolling back.
	}()

	start := time.Now()
	rows, err := tx.Query(queryCtx, c.query)
	if err != nil {
		slog.Warn("failed to execute SQL query", slog.Any("error", err), slog.String("driver", c.driver),
			slog.String("name", c.Name), slog.Time("start_time", start), slog.Duration("duration", time.Since(start)),
		)
		return false
	}

	count, err := c.processPostgresResults(queryCtx, rows)
	end := time.Now()
	c.batch.Flush(execCtx)

	// Commit only if all the results were processed (see [Collector.executeQuery]).
	ok := err == nil
	if !ok {
		slog.Warn("error while processing SQL query results", slog.Any("error", err), slog.String("driver", c.driver),
			slog.String("name", c.Name), slog.Int("successfully_processed_rows", count),
		)
	} else if err = tx.Commit(queryCtx); err != nil {
		ok = false
		slog.Warn("failed to commit SQL transaction", slog.Any("error", err), slog.String("driver", c.driver),
			slog.String("name", c.Name), slog.Int("successfully_processed_rows", count),
		)
	} else {
		slog.Debug("SQL query completed successfully", slog.String("driver", c.driver), slog.String("name", c.Name),
			slog.Int("rows", count), slog.Time("start_time", start), slog.Duration("duration", end.Sub(start)),
		)
	}

	if ok || count > 0 {
		c.checkpointMu.Lock()
		if start.UTC().After(c.prevStart) {
			c.prevStart = start.UTC()
			c.prevEnd = end.UTC()
		}
		c.checkpointMu.Unlock()
	}

	return ok
}

// PostgreSQL-specific variant of [Collector.processResults]. Using [pgx]
// instead of [sql] for better performance and PostgreSQL feature support.
func (c *Collector) processPostgresResults(ctx context.Context, rows pgx.Rows) (int, error) {
	fields := rows.FieldDescriptions()
	size := len(fields)
	cols := make([]string, size) // Shared by all the rows of the result-set, so it's read-only.
	vals := make([]any, size)    // Reused by [pgx.ForEachRow] for each row, so it's copied below.
	ptrs := make([]any, size)
	for i := range size {
		cols[i] = fields[i].Name
		ptrs[i] = &vals[i]
	}

	var scanned int
	_, err := pgx.ForEachRow(rows, ptrs, func() error { // [pgx.ForEachRow] closes [pgx.Rows] automatically.
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("query result processing canceled: %w", err)
		}
		row := flow.Row{Cols: cols, Vals: slices.Clone(vals)}
		c.batch.AddItem(ctx, row) // Async I/O, but it doesn't matter which ctx we use (detached by batcher anyway).
		scanned++
		return nil
	})
	if err != nil {
		return scanned, fmt.Errorf("row processing error: %w", err)
	}

	return scanned, nil
}
