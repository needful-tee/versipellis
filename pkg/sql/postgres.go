package sql

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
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

// Never called directly, only through [Collector.Start] when the driver is PostgreSQL.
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

func redshiftURI(conn string) (string, error) {
	after, _ := strings.CutPrefix(conn, "jdbc:")
	suffix, found := strings.CutPrefix(after, "redshift://")
	if !found {
		return conn, nil
	}
	uri, err := url.ParseRequestURI("postgres://" + suffix)
	if err != nil {
		// Report only the cause, without the URI: it may contain a password, which nothing would redact.
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return "", fmt.Errorf("invalid Redshift URI: %w", err)
	}

	// Support ";" as a parameter separator: without an initial "?", the parameters are initially parsed as
	// part of the host or the path. With one, ";" is invalid in regular URL queries. The parameters stay
	// escaped, so each one is decoded exactly once, and invalid ones are reported by pgx.
	host, hostParams, _ := strings.Cut(uri.Host, ";")
	hostParams = strings.ReplaceAll(hostParams, "%", "%25") // The only ASCII escape that URL hosts may contain.
	path, pathParams, _ := strings.Cut(uri.EscapedPath(), ";")
	params := slices.DeleteFunc([]string{hostParams, pathParams, uri.RawQuery}, func(s string) bool { return s == "" })

	// Add default port to hosts that don't have one (a "port" parameter, if any, overrides all of them).
	var hosts []string
	for host := range strings.SplitSeq(host, ",") {
		// A colon after the last "]" (if any) is a port separator, otherwise it's part of an IPv6 address.
		hasPort := strings.LastIndexByte(host, ':') > strings.LastIndexByte(host, ']')
		if !hasPort {
			host = fmt.Sprintf("%s:%d", host, 5439)
		}
		hosts = append(hosts, host)
	}

	uri.RawPath = path
	uri.Path, _ = url.PathUnescape(path) // Can't fail: the parser already validated it.
	uri.RawQuery = redshiftParams(strings.ReplaceAll(strings.Join(params, "&"), ";", "&"))
	uri.Host = strings.Join(hosts, ",")

	return uri.String(), nil
}

var redshiftParamAliases = map[string]string{
	"applicationname": "application_name",
	"pwd":             "password",
	"uid":             "user",
}

// redshiftParams translates the "&"-separated parameters of an Amazon Redshift URI to PostgreSQL's: names are
// lower-cased (JDBC's are case-insensitive, unlike PostgreSQL's), JDBC-specific names are replaced with their
// PostgreSQL equivalents, and "ssl=true/false" becomes "sslmode=verify-full/disable" unless "sslmode" is specified.
// Values are kept as-is (still escaped). Translating "PWD" also lets pgx redact its value in error messages.
func redshiftParams(rawQuery string) string {
	var params []string
	var sslMode string
	hasSSLMode := false

	for param := range strings.SplitSeq(rawQuery, "&") {
		if param == "" {
			continue
		}

		key, value, found := strings.Cut(param, "=")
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
		case key == "sslmode":
			hasSSLMode = true
		}

		if found {
			key += "=" + value
		}
		params = append(params, key)
	}

	if sslMode != "" && !hasSSLMode {
		params = append(params, "sslmode="+sslMode)
	}
	return strings.Join(params, "&")
}

// Never called directly, only through [Collector.executeQuery] when the driver is PostgreSQL.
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
