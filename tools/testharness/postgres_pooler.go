package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

const pgbouncerImage = "docker.io/edoburu/pgbouncer:v1.26.1-p0@sha256:488422e38cff912895d0d65d8963fcd306e6ac589a724398b6eb8e294e94d624"

// all serving controls share one database/user pool of 45 backend connections.
// migration and test diagnostics use the direct URL, outside that pool.
const testPoolerConfig = `[databases]
* = host=database port=5432

[pgbouncer]
listen_addr = 0.0.0.0
listen_port = 6432
unix_socket_dir = /tmp
pidfile = /tmp/pgbouncer.pid
auth_type = md5
auth_file = /etc/pgbouncer/userlist.txt
auth_user = postgres
auth_query = SELECT usename, passwd FROM pg_catalog.pg_shadow WHERE usename=$1 AND (valuntil IS NULL OR valuntil>CURRENT_TIMESTAMP)
admin_users = postgres
pool_mode = transaction
default_pool_size = 45
reserve_pool_size = 0
max_db_connections = 45
max_client_conn = 256
max_prepared_statements = 1024
ignore_startup_parameters = extra_float_digits
`

func startPostgresPooler(ctx context.Context) ([]string, func() error, error) {
	for _, image := range []string{postgresImage, pgbouncerImage} {
		if err := prepareFixtureImage(ctx, image); err != nil {
			return nil, nil, err
		}
	}
	topology, err := network.New(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("create disposable PostgreSQL pooler network: %w", err)
	}
	var server *postgres.PostgresContainer
	var pooler testcontainers.Container
	cleanup := func() error {
		var result error
		if pooler != nil {
			result = errors.Join(result, terminate(pooler))
		}
		if server != nil {
			result = errors.Join(result, terminate(server))
		}
		remove, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		if err := topology.Remove(remove); err != nil {
			result = errors.Join(result, fmt.Errorf("remove disposable PostgreSQL pooler network: %w", err))
		}
		return result
	}
	server, err = postgres.Run(ctx, postgresImage, postgres.BasicWaitStrategies(), loopbackPort("5432"),
		network.WithNetwork([]string{"database"}, topology))
	if err != nil {
		return nil, cleanup, fmt.Errorf("start pooler's disposable PostgreSQL: %w", err)
	}
	direct, err := server.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return nil, cleanup, fmt.Errorf("read pooler's direct PostgreSQL URL: %w", err)
	}
	pooler, err = testcontainers.Run(ctx, pgbouncerImage,
		network.WithNetwork([]string{"pooler"}, topology),
		testcontainers.WithExposedPorts("6432/tcp"), loopbackPort("6432"),
		testcontainers.WithEntrypoint("/usr/bin/pgbouncer"),
		testcontainers.WithCmd("/etc/pgbouncer/pgbouncer.ini"),
		testcontainers.WithFiles(
			testcontainers.ContainerFile{Reader: strings.NewReader(testPoolerConfig),
				ContainerFilePath: "/etc/pgbouncer/pgbouncer.ini", FileMode: 0644},
			testcontainers.ContainerFile{Reader: strings.NewReader("\"postgres\" \"postgres\"\n"),
				ContainerFilePath: "/etc/pgbouncer/userlist.txt", FileMode: 0644},
		),
		testcontainers.WithWaitStrategy(wait.ForLog("process up: PgBouncer").WithStartupTimeout(30*time.Second)),
	)
	if err != nil {
		return nil, cleanup, fmt.Errorf("start disposable PgBouncer: %w", err)
	}
	host, err := pooler.Host(ctx)
	if err != nil {
		return nil, cleanup, fmt.Errorf("read disposable PgBouncer host: %w", err)
	}
	port, err := pooler.MappedPort(ctx, "6432/tcp")
	if err != nil {
		return nil, cleanup, fmt.Errorf("read disposable PgBouncer port: %w", err)
	}
	pooled := "postgres://postgres:postgres@" + net.JoinHostPort(host, port.Port()) + "/postgres?sslmode=disable"
	return []string{"-tnl-test-postgres-url=" + direct, "-tnl-test-postgres-pooled-url=" + pooled}, cleanup, nil
}
