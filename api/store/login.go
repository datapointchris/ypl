package store

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// defaultPort is the port a Login reaches when POSTGRES_PORT is unset.
const defaultPort = "5432"

// Login is a Postgres database and the role that logs in to it. The server
// logs in as the database's app role, which reads and writes rows, and the
// migrations log in as its owner, which alone changes the schema.
type Login struct {
	Host     string
	Port     string
	Username string
	Password string
	Database string
}

// LoginFromEnv reads POSTGRES_HOST, POSTGRES_PORT (5432 when unset),
// POSTGRES_USERNAME, POSTGRES_PASSWORD and POSTGRES_DB. The error names every
// one of the four required that is unset.
func LoginFromEnv() (Login, error) {
	var missing []string
	require := func(name string) string {
		value := os.Getenv(name)
		if value == "" {
			missing = append(missing, name)
		}
		return value
	}
	login := Login{
		Host:     require("POSTGRES_HOST"),
		Port:     os.Getenv("POSTGRES_PORT"),
		Username: require("POSTGRES_USERNAME"),
		Password: require("POSTGRES_PASSWORD"),
		Database: require("POSTGRES_DB"),
	}
	if login.Port == "" {
		login.Port = defaultPort
	}
	if len(missing) > 0 {
		return Login{}, fmt.Errorf("%s unset: set each to the database and the role to log in as, its owner for ypl-api migrate and its app role for the server", strings.Join(missing, ", "))
	}
	return login, nil
}

// String names the database and the role, and leaves the password out, so a
// log line can carry it.
func (l Login) String() string {
	return fmt.Sprintf("%s@%s/%s", l.Username, net.JoinHostPort(l.Host, l.Port), l.Database)
}

// connectTimeout bounds one attempt to connect. A host that drops packets then
// fails its dial in seconds rather than at the system's TCP timeout.
const connectTimeout = 5 * time.Second

// URL is the connection string pgx reads. Every value is escaped, so a
// password holding any character reaches the server as it is.
func (l Login) URL() string {
	return (&url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(l.Username, l.Password),
		Host:     net.JoinHostPort(l.Host, l.Port),
		Path:     "/" + l.Database,
		RawQuery: fmt.Sprintf("connect_timeout=%d", int(connectTimeout.Seconds())),
	}).String()
}

// maxApplicationName is the most bytes of an application name the server
// keeps, one less than its NAMEDATALEN.
const maxApplicationName = 63

// connConfig is the configuration of one connection as l, which names itself
// to the server as application, as pg_stat_activity shows it.
func (l Login) connConfig(application string) (*pgx.ConnConfig, error) {
	config, err := pgx.ParseConfig(l.URL())
	if err != nil {
		return nil, fmt.Errorf("read the login %s: %w", l, err)
	}
	if len(application) > maxApplicationName {
		application = application[:maxApplicationName]
	}
	config.RuntimeParams["application_name"] = application
	return config, nil
}

// serverWait is how long a process waits for its first connection. A
// cluster's network policy can drop a new pod's connections for a moment after
// it starts, and the Postgres server may be starting beside it.
const serverWait = 60 * time.Second

// serverRetry is the wait between two attempts to reach the server.
const serverRetry = 2 * time.Second

// passingAnswers are the SQLSTATEs a server gives while it cannot serve yet:
// starting up, recovering or shutting down (57P01 to 57P03), or out of
// connections (53300). Each passes with time, so each is waited on.
var passingAnswers = map[string]bool{"57P01": true, "57P02": true, "57P03": true, "53300": true}

// waitForServer runs ping until it succeeds, for up to serverWait. A server
// that cannot be reached, or that answers one of passingAnswers, is waited on.
// Any other answer, such as a wrong password or an absent database, fails at
// once, because waiting cannot change it.
func waitForServer(ctx context.Context, login Login, ping func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, serverWait)
	defer cancel()
	for {
		err := ping(ctx)
		var answered *pgconn.PgError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &answered) && !passingAnswers[answered.Code]:
			return fmt.Errorf("connect to %s: %w", login, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("could not reach %s within %v: %w", login, serverWait, err)
		case <-time.After(serverRetry):
		}
	}
}
