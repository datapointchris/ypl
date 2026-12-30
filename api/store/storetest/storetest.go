// Package storetest gives a test a migrated database of its own. One Postgres
// container serves the whole test binary, or the server TEST_DATABASE_URL
// names, and each test clones a migrated template, which is cheaper than
// migrating.
//
// The server's login, a superuser, only creates the roles and the databases.
// The template is migrated by its owner, and each test logs in as the app
// role, as the server does, so a grant the cluster would not give fails a test.
package storetest

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/datapointchris/ypl/api/store"
)

// image is the Postgres the cluster runs.
const image = "postgres:16.16-alpine@sha256:e7642ac3e515e24afb33f63eb6a21f3326e4c0ae6110129f5ef206ee48502c93"

// templateName is this binary's template. `go test ./...` runs one binary per
// package against one TEST_DATABASE_URL server, and Postgres refuses to clone
// a template another session is dropping or connected to, so no two binaries
// share one.
var templateName = fmt.Sprintf("ypl_test_template_%d", os.Getpid())

// The roles are named as the cluster names a database ypl_test's, and every
// binary shares them. Each clone copies the grants the template's default
// privileges gave.
const (
	ownerRole     = "ypl_test"
	appRole       = ownerRole + "_app"
	ownerPassword = "ypl-owner"
	appPassword   = "ypl-app"
)

// rolesLockKey is the advisory lock a binary holds while it creates the
// roles, because two binaries creating one role at once collide in pg_authid.
const rolesLockKey int64 = 0x79706c_7465737401

// createRoles creates or updates the owner and app roles, their passwords
// bound as settings so no value is quoted into the statement.
const createRoles = `
DO $$
DECLARE
	owner_role text := current_setting('storetest.owner_role');
	app_role text := current_setting('storetest.app_role');
BEGIN
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = owner_role) THEN
		EXECUTE format('CREATE ROLE %I', owner_role);
	END IF;
	IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = app_role) THEN
		EXECUTE format('CREATE ROLE %I', app_role);
	END IF;
	EXECUTE format('ALTER ROLE %I LOGIN PASSWORD %L', owner_role, current_setting('storetest.owner_password'));
	EXECUTE format('ALTER ROLE %I LOGIN PASSWORD %L', app_role, current_setting('storetest.app_password'));
END;
$$`

// What the cluster gives a declared database's app role, on an empty
// database.
var appRoleGrants = []string{
	"REVOKE ALL ON DATABASE %[1]s FROM PUBLIC",
	"GRANT CONNECT ON DATABASE %[1]s TO %[3]s",
	"GRANT USAGE ON SCHEMA public TO %[3]s",
	"REVOKE CREATE ON SCHEMA public FROM PUBLIC, %[3]s",
	"ALTER DEFAULT PRIVILEGES FOR ROLE %[2]s GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %[3]s",
	"ALTER DEFAULT PRIVILEGES FOR ROLE %[2]s GRANT USAGE ON SEQUENCES TO %[3]s",
	"ALTER DEFAULT PRIVILEGES FOR ROLE %[2]s GRANT USAGE ON SCHEMAS TO %[3]s",
}

var (
	prepareServer sync.Once
	adminURL      string
	errPrepare    error
	databases     atomic.Int64
)

// Login answers the app role's login to an empty migrated database the test
// owns. A short run skips, because the commit gate runs short and this needs a
// server.
func Login(t testing.TB) store.Login {
	t.Helper()
	name := newDatabase(t, templateName)
	return login(t, name, appRole, appPassword)
}

// Unmigrated answers the owner's and the app role's logins to a database the
// test owns that no migration has reached.
func Unmigrated(t testing.TB) (owner, app store.Login) {
	t.Helper()
	name := newDatabase(t, "template0")
	return login(t, name, ownerRole, ownerPassword), login(t, name, appRole, appPassword)
}

// Open answers a store over a database Login made, closed when the test ends.
func Open(t testing.TB) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), Login(t), "storetest")
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}

// Env is login as the five variables a server or a job reads it from.
func Env(login store.Login) []string {
	return []string{
		"POSTGRES_HOST=" + login.Host,
		"POSTGRES_PORT=" + login.Port,
		"POSTGRES_USERNAME=" + login.Username,
		"POSTGRES_PASSWORD=" + login.Password,
		"POSTGRES_DB=" + login.Database,
	}
}

// newDatabase creates a database the test owns from template, owned by the
// owner role and open to the app role.
func newDatabase(t testing.TB, template string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("needs a Postgres server, which a short run does not start")
	}
	prepareServer.Do(func() { adminURL, errPrepare = startServerWithTemplate(context.Background()) })
	if errPrepare != nil {
		t.Fatalf("prepare Postgres: %v", errPrepare)
	}
	ctx := context.Background()
	name := fmt.Sprintf("ypl_test_%d_%d", os.Getpid(), databases.Add(1))
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatalf("connect to Postgres: %v", err)
	}
	defer func() { _ = admin.Close(ctx) }()
	clone, owner, app := pgx.Identifier{name}.Sanitize(), pgx.Identifier{ownerRole}.Sanitize(), pgx.Identifier{appRole}.Sanitize()
	statements := []string{
		fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s OWNER %s", clone, pgx.Identifier{template}.Sanitize(), owner),
		fmt.Sprintf("REVOKE ALL ON DATABASE %s FROM PUBLIC", clone),
		fmt.Sprintf("GRANT CONNECT ON DATABASE %s TO %s", clone, app),
	}
	for _, statement := range statements {
		if _, err := admin.Exec(ctx, statement); err != nil {
			t.Fatalf("create the database %s: %v", name, err)
		}
	}
	if template == "template0" {
		grantAppRole(t, name)
	}
	return name
}

// grantAppRole gives the app role of the empty database name what the cluster
// gives it.
func grantAppRole(t testing.TB, name string) {
	t.Helper()
	ctx := context.Background()
	inDatabase, err := pgx.Connect(ctx, withDatabase(adminURL, name))
	if err != nil {
		t.Fatalf("connect to %s: %v", name, err)
	}
	defer func() { _ = inDatabase.Close(ctx) }()
	if err := grantAs(ctx, inDatabase, name); err != nil {
		t.Fatal(err)
	}
}

func grantAs(ctx context.Context, conn *pgx.Conn, name string) error {
	database, owner, app := pgx.Identifier{name}.Sanitize(), pgx.Identifier{ownerRole}.Sanitize(), pgx.Identifier{appRole}.Sanitize()
	for _, grant := range appRoleGrants {
		if _, err := conn.Exec(ctx, fmt.Sprintf(grant, database, owner, app)); err != nil {
			return fmt.Errorf("grant the app role on %s: %w", name, err)
		}
	}
	return nil
}

func login(t testing.TB, database, user, password string) store.Login {
	t.Helper()
	parsed, err := url.Parse(adminURL)
	if err != nil {
		t.Fatalf("read the server's address: %v", err)
	}
	return store.Login{Host: parsed.Hostname(), Port: parsed.Port(), Username: user, Password: password, Database: database}
}

func startContainer(ctx context.Context) (string, error) {
	container, err := tcpostgres.Run(ctx, image,
		tcpostgres.WithDatabase("ypl_test"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)
	if err != nil {
		return "", fmt.Errorf("start a container: %w", err)
	}
	server, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return "", fmt.Errorf("read the container's address: %w", err)
	}
	return server, nil
}

func startServerWithTemplate(ctx context.Context) (string, error) {
	server := os.Getenv("TEST_DATABASE_URL")
	if server == "" {
		var err error
		if server, err = startContainer(ctx); err != nil {
			return "", err
		}
	}
	admin, err := pgx.Connect(ctx, server)
	if err != nil {
		return "", fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = admin.Close(ctx) }()
	template, owner := pgx.Identifier{templateName}.Sanitize(), pgx.Identifier{ownerRole}.Sanitize()
	if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+template); err != nil {
		return "", fmt.Errorf("drop an old template: %w", err)
	}
	if err := createRolesAs(ctx, admin); err != nil {
		return "", err
	}
	if _, err := admin.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s OWNER %s", template, owner)); err != nil {
		return "", fmt.Errorf("create the template: %w", err)
	}
	inTemplate, err := pgx.Connect(ctx, withDatabase(server, templateName))
	if err != nil {
		return "", fmt.Errorf("connect to the template: %w", err)
	}
	defer func() { _ = inTemplate.Close(ctx) }()
	if err := grantAs(ctx, inTemplate, templateName); err != nil {
		return "", err
	}
	parsed, err := url.Parse(server)
	if err != nil {
		return "", fmt.Errorf("read the server's address: %w", err)
	}
	owned := store.Login{Host: parsed.Hostname(), Port: parsed.Port(), Username: ownerRole, Password: ownerPassword, Database: templateName}
	if _, err := store.Migrate(ctx, owned); err != nil {
		return "", fmt.Errorf("migrate the template: %w", err)
	}
	return server, nil
}

func createRolesAs(ctx context.Context, admin *pgx.Conn) error {
	tx, err := admin.Begin(ctx)
	if err != nil {
		return fmt.Errorf("create the roles: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", rolesLockKey); err != nil {
		return fmt.Errorf("wait for another binary creating the roles: %w", err)
	}
	for setting, value := range map[string]string{
		"storetest.owner_role":     ownerRole,
		"storetest.app_role":       appRole,
		"storetest.owner_password": ownerPassword,
		"storetest.app_password":   appPassword,
	} {
		if _, err := tx.Exec(ctx, "SELECT set_config($1, $2, true)", setting, value); err != nil {
			return fmt.Errorf("bind %s: %w", setting, err)
		}
	}
	if _, err := tx.Exec(ctx, createRoles); err != nil {
		return fmt.Errorf("create the roles: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("create the roles: %w", err)
	}
	return nil
}

func withDatabase(server, name string) string {
	parsed, err := url.Parse(server)
	if err != nil {
		return server
	}
	parsed.Path = "/" + strings.TrimPrefix(name, "/")
	return parsed.String()
}
