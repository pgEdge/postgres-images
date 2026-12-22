package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

const (
	// postgresStabilizationPeriod is the duration to wait after PostgreSQL
	// passes readiness checks to allow background workers, extensions, and
	// internal caches to fully initialize before running tests.
	postgresStabilizationPeriod = 2 * time.Second
)

// Test represents a single test case
type Test struct {
	Name           string
	Cmd            string
	ExpectedOutput func(exitCode int, output string) error
	MinimalOnly    bool // Only run on minimal-or-later (needs the pgEdge extensions)
	StandardOnly   bool // Only run on standard-or-later flavors (standard, coldfront)
	ColdfrontOnly  bool // Only run on the coldfront flavor

	// TEMPORARY: see hasTokenizerBM25. Remove this field, every use of it, and
	// the tests it guards once PG 19 has pg_tokenizer and vchord_bm25 builds.
	TokenizerBM25Only bool
}

// includesMinimal reports whether a flavor ships the pgEdge extensions minimal
// adds. postgres, the bare server, does not.
func includesMinimal(flavor string) bool {
	return flavor == "minimal" || includesStandard(flavor)
}

// includesStandard reports whether a flavor ships everything standard does.
// coldfront is chained FROM standard, so it is a superset.
func includesStandard(flavor string) bool {
	return flavor == "standard" || flavor == "coldfront"
}

// TestRunner manages container lifecycle and test execution
type TestRunner struct {
	cli         *client.Client
	ctx         context.Context
	containerID string
	image       string
	flavor      string
}

// DefaultEntrypointRunner tests the image with its default entrypoint
type DefaultEntrypointRunner struct {
	cli   *client.Client
	ctx   context.Context
	image string
}

func main() {
	image, flavor := parseFlags()

	// TEMPORARY: see hasTokenizerBM25.
	if major := pgMajorFromImage(image); major >= 19 {
		hasTokenizerBM25 = false
	}

	// Derive the expected spock major version from the image tag (e.g.
	// "...-spock6.0.0-beta1-standard" -> "6"). Used to assert that the image
	// actually ships the spock version its tag advertises.
	spockMajor := spockMajorFromImage(image)
	coldfrontVersion = coldfrontVersionFromImage(image)
	pgMajor = pgMajorFromImage(image)

	printHeader(image, flavor)

	cli, ctx := setupDockerClient()
	defaultRunner := &DefaultEntrypointRunner{
		cli:   cli,
		ctx:   ctx,
		image: image,
	}

	errorCount := runEntrypointTests(defaultRunner, flavor)
	errorCount += runExtensionTests(cli, ctx, image, flavor, spockMajor)

	printSummary(errorCount, flavor, spockMajor)
	if errorCount > 0 {
		os.Exit(1)
	}
}

// spockMajorFromImage extracts the spock major version from an image reference's
// tag, e.g. "ghcr.io/pgedge/pgedge-postgres:16.14-spock6.0.0-beta1-standard-1"
// or "...:16-spock6-standard" both yield "6". It returns "" when no spock
// version can be determined, in which case the version assertion is skipped.
func spockMajorFromImage(image string) string {
	// Isolate the tag: the portion after the final ':'. Registry ports (e.g.
	// "127.0.0.1:5000/...") use earlier colons, so the last one starts the tag.
	tag := image
	if idx := strings.LastIndex(image, ":"); idx != -1 {
		tag = image[idx+1:]
	}

	idx := strings.Index(tag, "spock")
	if idx == -1 {
		return ""
	}

	var major strings.Builder
	for _, c := range tag[idx+len("spock"):] {
		if c < '0' || c > '9' {
			break
		}
		major.WriteRune(c)
	}
	return major.String()
}

// pgMajor is the PostgreSQL major the image tag advertises, e.g. 18.
var pgMajor int

// coldfrontVersion is the ColdFront version the image tag advertises, e.g.
// "1.0.0" for "...-coldfront1.0.0-1"; empty when the tag names none.
var coldfrontVersion string

// coldfrontVersionFromImage extracts the ColdFront version from an image
// reference's tag: "...:18.7-spock5.0.15-coldfront1.0.0-1" and
// "...:18-spock5-coldfront1.0.0" both yield "1.0.0", and a pre-release such as
// "...-coldfront1.1.0-rc1-2" yields "1.1.0-rc1". A trailing all-digit segment
// is the epoch. It returns "" for a tag without a ColdFront version, such as
// "...:18-spock5-coldfront", and the version assertion is then skipped.
func coldfrontVersionFromImage(image string) string {
	tag := image
	if idx := strings.LastIndex(image, ":"); idx > strings.LastIndex(image, "/") {
		tag = image[idx+1:]
	}

	idx := strings.LastIndex(tag, "-coldfront")
	if idx == -1 {
		return ""
	}
	version := tag[idx+len("-coldfront"):]

	if dash := strings.LastIndex(version, "-"); dash != -1 {
		if _, err := strconv.Atoi(version[dash+1:]); err == nil {
			version = version[:dash]
		}
	}
	return version
}

// coldfrontPackageMatches reports whether an installed pgedge-coldfront
// version-release is the ColdFront version a tag advertises. RPM keeps a
// pre-release in the release field, so 1.1.0-rc1 ships as 1.1.0-rc1_1 and the
// final 1.0.0 as 1.0.0-1; the final version must not accept 1.0.0-beta4_1.
func coldfrontPackageMatches(installed, version string) bool {
	rest, ok := strings.CutPrefix(installed, version)
	if !ok {
		return false
	}
	if strings.Contains(version, "-") {
		return strings.HasPrefix(rest, "_")
	}
	return len(rest) > 1 && rest[0] == '-' && rest[1] >= '0' && rest[1] <= '9'
}

// TEMPORARY: pg_tokenizer and vchord_bm25 have no PG 19 build, so the PG 19
// packagelists omit them. Tests that need either are skipped there, and
// pg_tokenizer is left out of shared_preload_libraries. Delete this, the
// Test.TokenizerBM25Only field and the tests it guards once both ship for
// PG 19; the suite is then the same on every major again.
var hasTokenizerBM25 = true

// pgMajorFromImage extracts the PostgreSQL major from an image reference's tag,
// e.g. "...:18.6-spock5.0.13-standard-1" yields 18 and "...:19-spock5-minimal"
// yields 19. It returns 0 when the reference has no tag or the tag does not
// start with a number. Only a colon after the last "/" starts a tag, so the
// port in an untagged "127.0.0.1:5000/pgedge-postgres" is not read as a major.
func pgMajorFromImage(image string) int {
	tag := ""
	if idx := strings.LastIndex(image, ":"); idx > strings.LastIndex(image, "/") {
		tag = image[idx+1:]
	}

	var digits strings.Builder
	for _, c := range tag {
		if c < '0' || c > '9' {
			break
		}
		digits.WriteRune(c)
	}

	major, err := strconv.Atoi(digits.String())
	if err != nil {
		return 0
	}
	return major
}

func parseFlags() (string, string) {
	image := flag.String("image", "", "Docker image to test (required)")
	flavor := flag.String("flavor", "", "Image flavor: postgres, minimal, standard or coldfront (required)")
	flag.Parse()

	if *image == "" || *flavor == "" {
		fmt.Println("Usage: go run main.go -image <image> -flavor <postgres|minimal|standard|coldfront>")
		fmt.Println()
		fmt.Println("Arguments:")
		fmt.Println("  -image   Docker image to test (e.g., ghcr.io/pgedge/pgedge-postgres:17-spock5-standard)")
		fmt.Println("  -flavor  Image flavor: 'postgres', 'minimal', 'standard' or 'coldfront'")
		os.Exit(1)
	}

	if *flavor != "postgres" && !includesMinimal(*flavor) {
		log.Fatalf("Invalid flavor '%s'. Must be 'postgres', 'minimal', 'standard' or 'coldfront'", *flavor)
	}

	// The PostgreSQL major decides which extensions the image is expected to
	// ship, and that in turn decides shared_preload_libraries. Getting it wrong
	// does not merely skip an assertion: preloading a module the image does not
	// have stops the postmaster, so a reference we cannot read a major from is
	// refused here rather than misconfiguring the container. A digest-only
	// reference is the common case -- "@sha256:..." puts hex where the tag
	// belongs. CI retags by digest before calling this, so it passes a tag.
	if strings.Contains(*image, "@") {
		log.Fatalf("Image %q is a digest reference; pass a tagged one, e.g. %s:19.0-spock5.0.14-standard-1",
			*image, strings.SplitN(*image, "@", 2)[0])
	}
	if pgMajorFromImage(*image) == 0 {
		log.Fatalf("Cannot read a PostgreSQL major from image %q. The tag has to start with it, e.g. 18.7-... or 19.0-...", *image)
	}

	return *image, *flavor
}

func printHeader(image, flavor string) {
	fmt.Println("pgEdge Postgres Image Test Suite")
	fmt.Println()
	fmt.Printf("  Image:  %s\n", truncateString(image, 80))
	fmt.Printf("  Flavor: %s\n", flavor)
	fmt.Println()
}

func setupDockerClient() (*client.Client, context.Context) {
	ctx := context.Background()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		log.Fatalf("Error creating Docker client: %v", err)
	}
	return cli, ctx
}

func runEntrypointTests(runner *DefaultEntrypointRunner, flavor string) int {
	errorCount := 0

	// Phase 1: Test default entrypoint
	printPhaseHeader("Phase 1: Default Entrypoint Test")
	if err := runner.TestDefaultEntrypoint(); err != nil {
		errorCount++
		fmt.Printf("  Default entrypoint test                                ❌\n")
		log.Printf("    Error: %v", err)
	} else {
		fmt.Printf("  Default entrypoint test                                ✅\n")
	}
	fmt.Println()

	// Phase 2: Test Patroni entrypoint (standard and the flavors chained from it)
	if includesStandard(flavor) {
		printPhaseHeader("Phase 2: Patroni Entrypoint Test")
		if err := runner.TestPatroniEntrypoint(); err != nil {
			errorCount++
			fmt.Printf("  Patroni entrypoint test                                ❌\n")
			log.Printf("    Error: %v", err)
		} else {
			fmt.Printf("  Patroni entrypoint test                                ✅\n")
		}
		fmt.Println()
	}

	// Phase 2b: ColdFront's wrapper around that entrypoint
	if flavor == "coldfront" {
		printPhaseHeader("Phase 2b: ColdFront Entrypoint Test")
		if err := runner.TestColdfrontEntrypoint(); err != nil {
			errorCount++
			fmt.Printf("  ColdFront entrypoint test                              ❌\n")
			log.Printf("    Error: %v", err)
		} else {
			fmt.Printf("  ColdFront entrypoint test                              ✅\n")
		}
		fmt.Println()

		printPhaseHeader("Phase 2c: ColdFront Tools Through the Entrypoint")
		if err := runner.TestColdfrontTools(); err != nil {
			errorCount++
			fmt.Printf("  ColdFront tools test                                   ❌\n")
			log.Printf("    Error: %v", err)
		} else {
			fmt.Printf("  ColdFront tools test                                   ✅\n")
		}
		fmt.Println()
	}

	return errorCount
}

func runExtensionTests(cli *client.Client, ctx context.Context, image, flavor, spockMajor string) int {
	printPhaseHeader("Phase 3: Extension Tests")

	runner := &TestRunner{
		cli:    cli,
		ctx:    ctx,
		image:  image,
		flavor: flavor,
	}

	if err := runner.Start(); err != nil {
		log.Printf("Failed to start container: %v", err)
		// Start() handles its own cleanup on error via defer, but call cleanupContainer
		// as a safety net in case the container was created but not started
		runner.cleanupContainer()
		return 1
	}
	defer runner.Cleanup()

	tests := buildTestSuite(spockMajor)
	return runner.RunTests(tests)
}

func printPhaseHeader(title string) {
	fmt.Printf("%s\n", title)
	fmt.Println()
}

// skippedSuites describes the tests withheld on this image and why. A gate that
// silently skips is a gate nobody notices has outlived its cause, so the counts
// are printed on every run.
func skippedSuites(flavor string) []string {
	if !includesStandard(flavor) {
		return nil
	}

	var out []string
	if !hasTokenizerBM25 {
		n := 0
		for _, t := range getExtensionCustomScriptsTests() {
			if t.TokenizerBM25Only {
				n++
			}
		}
		out = append(out, fmt.Sprintf("%d skipped: image ships no pg_tokenizer/vchord_bm25 (see hasTokenizerBM25)", n))
	}
	return out
}

func printSummary(errorCount int, flavor, spockMajor string) {
	tests := buildTestSuite(spockMajor)
	extensionTests := 0
	for _, t := range tests {
		if t.MinimalOnly && !includesMinimal(flavor) {
			continue
		}
		if t.StandardOnly && !includesStandard(flavor) {
			continue
		}
		if t.ColdfrontOnly && flavor != "coldfront" {
			continue
		}
		if t.TokenizerBM25Only && !hasTokenizerBM25 {
			continue
		}
		extensionTests++
	}

	testsRun := 1 + extensionTests // default entrypoint + extensions
	if includesStandard(flavor) {
		testsRun++ // patroni entrypoint
	}
	if flavor == "coldfront" {
		testsRun += 2 // coldfront entrypoint, coldfront tools
	}

	fmt.Println()
	fmt.Println("Test Summary")
	fmt.Printf("  Tests Executed: %d\n", testsRun)
	for _, line := range skippedSuites(flavor) {
		fmt.Printf("  %s\n", line)
	}
	fmt.Printf("  Errors:         %d\n", errorCount)
	if errorCount == 0 {
		fmt.Printf("  Status:         ✅ ALL TESTS PASSED\n")
	} else {
		fmt.Printf("  Status:         ❌ SOME TESTS FAILED\n")
	}
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

// TestDefaultEntrypoint tests that the image starts correctly with its default entrypoint
func (r *DefaultEntrypointRunner) TestDefaultEntrypoint() error {
	fmt.Println("  Starting container with default entrypoint...")

	// Create container with default CMD (no custom postgres args)
	resp, err := r.cli.ContainerCreate(r.ctx, &container.Config{
		Image: r.image,
		Env: []string{
			"POSTGRES_PASSWORD=testpassword",
			"POSTGRES_USER=postgres",
			"POSTGRES_DB=testdb",
		},
		// No Cmd - use default entrypoint
	}, &container.HostConfig{}, nil, nil, "")
	if err != nil {
		return fmt.Errorf("error creating container: %w", err)
	}
	containerID := resp.ID
	defer func() {
		r.cli.ContainerStop(r.ctx, containerID, container.StopOptions{})
		r.cli.ContainerRemove(r.ctx, containerID, container.RemoveOptions{})
	}()

	if err := r.cli.ContainerStart(r.ctx, containerID, container.StartOptions{}); err != nil {
		return fmt.Errorf("error starting container: %w", err)
	}

	// Wait for PostgreSQL to be ready
	fmt.Println("  Waiting for PostgreSQL to be ready...")
	return r.waitForContainerCommand(
		containerID,
		[]string{"pg_isready", "-U", "postgres"},
		60*time.Second,
		1*time.Second,
		"PostgreSQL started successfully with default entrypoint!",
		"timeout waiting for PostgreSQL to be ready with default entrypoint",
	)
}

// TestPatroniEntrypoint tests that Patroni can start and initialize
func (r *DefaultEntrypointRunner) TestPatroniEntrypoint() error {
	fmt.Println("  Starting container with Patroni entrypoint...")

	patroniConfig := createPatroniTestConfig()
	containerID, err := r.startPatroniContainer(patroniConfig)
	if err != nil {
		return err
	}
	defer r.cleanupContainer(containerID)

	if err := r.cli.ContainerStart(r.ctx, containerID, container.StartOptions{}); err != nil {
		return fmt.Errorf("error starting container: %w", err)
	}

	return r.waitForPatroniAPI(containerID)
}

func createPatroniTestConfig() string {
	return `scope: pgedge-test
name: node1

restapi:
  listen: 0.0.0.0:8008
  connect_address: 127.0.0.1:8008

bootstrap:
  dcs:
    ttl: 30
    loop_wait: 10
    retry_timeout: 10
    maximum_lag_on_failover: 1048576
  initdb:
    - encoding: UTF8
    - data-checksums

postgresql:
  listen: 0.0.0.0:5432
  connect_address: 127.0.0.1:5432
  data_dir: /var/lib/pgsql/data
  authentication:
    superuser:
      username: postgres
      password: testpassword
    replication:
      username: replicator
      password: testpassword
`
}

func (r *DefaultEntrypointRunner) startPatroniContainer(patroniConfig string) (string, error) {
	// Use a here-document to safely write the config file without shell interpretation
	// This prevents command injection if patroniConfig contains special characters
	// The heredoc approach avoids needing to escape quotes or other shell metacharacters
	cmd := fmt.Sprintf(`cat > /tmp/patroni.yml <<'PATRONI_EOF'
%s
PATRONI_EOF
patroni /tmp/patroni.yml`, patroniConfig)

	resp, err := r.cli.ContainerCreate(r.ctx, &container.Config{
		Image: r.image,
		Env: []string{
			"PATRONI_SCOPE=pgedge-test",
			"PATRONI_NAME=node1",
		},
		Cmd: []string{
			"sh", "-c", cmd,
		},
	}, &container.HostConfig{}, nil, nil, "")
	if err != nil {
		return "", fmt.Errorf("error creating container: %w", err)
	}
	return resp.ID, nil
}

// TestColdfrontEntrypoint starts the image the way an operator passing server
// options does -- a leading "-c" rather than an explicit "postgres" -- and with
// a space in the role and database names, so both ways the wrapper can lose
// ColdFront's settings are covered.
func (r *DefaultEntrypointRunner) TestColdfrontEntrypoint() error {
	const (
		user = "cf user"
		db   = "cf db"
	)

	resp, err := r.cli.ContainerCreate(r.ctx, &container.Config{
		Image: r.image,
		Env: []string{
			"POSTGRES_PASSWORD=testpassword",
			"POSTGRES_USER=" + user,
			"POSTGRES_DB=" + db,
			"COLDFRONT_WAREHOUSE=wh",
		},
		// docker-entrypoint.sh only turns this into "postgres -c ..." after the
		// ColdFront wrapper has run, so the wrapper has to normalise it itself.
		Cmd: []string{"-c", "work_mem=8MB"},
	}, &container.HostConfig{}, nil, nil, "")
	if err != nil {
		return fmt.Errorf("error creating container: %w", err)
	}
	defer r.cleanupContainer(resp.ID)

	if err := r.cli.ContainerStart(r.ctx, resp.ID, container.StartOptions{}); err != nil {
		return fmt.Errorf("error starting container: %w", err)
	}

	psql := func(sql string) (string, error) {
		exitCode, out, err := execInContainer(r.cli, r.ctx, resp.ID,
			[]string{"psql", "-U", user, "-d", db, "-X", "-t", "-A", "-c", sql})
		if err != nil {
			return "", err
		}
		if exitCode != 0 {
			return "", fmt.Errorf("psql exited %d: %s", exitCode, strings.TrimSpace(out))
		}
		return strings.TrimSpace(out), nil
	}

	// A real query, not pg_isready: initdb's own bootstrap server answers before
	// the postmaster this test is about is listening.
	ready := false
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); {
		if _, err := psql("SELECT 1"); err == nil {
			ready = true
			break
		}
		time.Sleep(2 * time.Second)
	}
	if !ready {
		return fmt.Errorf("timeout waiting for PostgreSQL to be ready")
	}

	checks := []struct {
		name, sql, want string
	}{
		// Present only if the leading option did not bypass the wrapper.
		{"shared_preload_libraries", "SHOW shared_preload_libraries", "pg_duckdb,coldfront"},
		// The operator's own argument is appended last and still wins.
		{"work_mem", "SHOW work_mem", "8MB"},
		{"coldfront.warehouse", "SHOW coldfront.warehouse", "wh"},
		// Spaces have to be quoted, not split into further libpq keywords.
		{"coldfront.local_pg_dsn", "SHOW coldfront.local_pg_dsn",
			"host='/var/run/postgresql' dbname='" + db + "' user='" + user + "' application_name=coldfront_pglocal"},
	}
	for _, c := range checks {
		got, err := psql(c.sql)
		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
		if got != c.want {
			return fmt.Errorf("%s = %q, want %q", c.name, got, c.want)
		}
	}

	// Connects back over that DSN, which a value split on its spaces could not do.
	if _, err := psql("CREATE EXTENSION IF NOT EXISTS coldfront CASCADE; SELECT coldfront.ensure_pg_attached()"); err != nil {
		return fmt.Errorf("ensure_pg_attached: %w", err)
	}
	return nil
}

// TestColdfrontTools runs each ColdFront tool through the entrypoint and checks
// that the arguments reach it unchanged. Nothing listens on PGPORT, so each
// run fails at its connection; the log prefix says which code path got there:
// a management subcommand logs "<subcommand>: ", the default archive run logs
// "connect pg: ". COLDFRONT_PG_DSN is set on purpose: an entrypoint that turned
// it into "-config <file>" ahead of the arguments sent "register" to the
// default archive run and gave the compactor a flag it does not define.
func (r *DefaultEntrypointRunner) TestColdfrontTools() error {
	env := []string{
		"PGHOST=127.0.0.1",
		"PGPORT=1",
		"COLDFRONT_PG_DSN=host=127.0.0.1 port=1 dbname=x user=y",
	}
	cases := []struct {
		name      string
		cmd       []string
		want      string
		forbidden []string
	}{
		{"archiver register", []string{"archiver", "register", "--table", "t", "--period", "monthly", "--hot-period", "3 months"},
			"register: ", []string{"connect pg:", "flag provided but not defined"}},
		{"partitioner list", []string{"partitioner", "list"},
			"list: ", []string{"flag provided but not defined"}},
		{"compactor", []string{"compactor", "--table", "t"},
			"compactor: connect postgres: ", []string{"flag provided but not defined"}},
		{"archiver -version", []string{"archiver", "-version"},
			"archiver v", nil},
	}
	for _, c := range cases {
		out, err := r.runOnce(c.cmd, env)
		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
		if c.want != "" && !strings.Contains(out, c.want) {
			return fmt.Errorf("%s: output lacks %q:\n%s", c.name, c.want, strings.TrimSpace(out))
		}
		for _, f := range c.forbidden {
			if strings.Contains(out, f) {
				return fmt.Errorf("%s: output has %q:\n%s", c.name, f, strings.TrimSpace(out))
			}
		}
		fmt.Printf("  %-55s✅\n", c.name)
	}
	return nil
}

// runOnce runs the image with cmd to completion and returns its combined
// output; the exit code is the tool's and is not checked here.
func (r *DefaultEntrypointRunner) runOnce(cmd, env []string) (string, error) {
	resp, err := r.cli.ContainerCreate(r.ctx, &container.Config{Image: r.image, Cmd: cmd, Env: env},
		&container.HostConfig{}, nil, nil, "")
	if err != nil {
		return "", fmt.Errorf("error creating container: %w", err)
	}
	defer r.cleanupContainer(resp.ID)

	if err := r.cli.ContainerStart(r.ctx, resp.ID, container.StartOptions{}); err != nil {
		return "", fmt.Errorf("error starting container: %w", err)
	}
	ctx, cancel := context.WithTimeout(r.ctx, 60*time.Second)
	defer cancel()
	statusCh, errCh := r.cli.ContainerWait(ctx, resp.ID, container.WaitConditionNotRunning)
	select {
	case err := <-errCh:
		if err != nil {
			return "", fmt.Errorf("waiting for container: %w", err)
		}
	case <-statusCh:
	}

	logs, err := r.cli.ContainerLogs(r.ctx, resp.ID, container.LogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		return "", fmt.Errorf("reading logs: %w", err)
	}
	defer logs.Close()
	var buf bytes.Buffer
	if _, err := stdcopy.StdCopy(&buf, &buf, logs); err != nil {
		return "", fmt.Errorf("reading logs: %w", err)
	}
	return buf.String(), nil
}

func (r *DefaultEntrypointRunner) cleanupContainer(containerID string) {
	r.cli.ContainerStop(r.ctx, containerID, container.StopOptions{})
	r.cli.ContainerRemove(r.ctx, containerID, container.RemoveOptions{})
}

func (r *DefaultEntrypointRunner) waitForPatroniAPI(containerID string) error {
	fmt.Println("  Waiting for Patroni to initialize...")
	return r.waitForContainerCommand(
		containerID,
		[]string{"curl", "-sf", "http://127.0.0.1:8008/health"},
		90*time.Second,
		2*time.Second,
		"Patroni started and responding on REST API!",
		"timeout waiting for Patroni to initialize",
	)
}

// waitForContainerCommand executes a command in a container repeatedly until it succeeds or times out
func (r *DefaultEntrypointRunner) waitForContainerCommand(
	containerID string,
	cmd []string,
	timeout time.Duration,
	interval time.Duration,
	successMsg string,
	timeoutMsg string,
) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		execID, err := r.cli.ContainerExecCreate(r.ctx, containerID, container.ExecOptions{
			Cmd:          cmd,
			AttachStdout: true,
			AttachStderr: true,
		})
		if err != nil {
			time.Sleep(interval)
			continue
		}

		execResp, err := r.cli.ContainerExecAttach(r.ctx, execID.ID, container.ExecAttachOptions{})
		if err != nil {
			time.Sleep(interval)
			continue
		}
		execResp.Close()

		inspectResp, err := r.cli.ContainerExecInspect(r.ctx, execID.ID)
		if err != nil {
			time.Sleep(interval)
			continue
		}
		if inspectResp.ExitCode == 0 {
			fmt.Printf("  %s\n", successMsg)
			return nil
		}
		time.Sleep(interval)
	}

	return fmt.Errorf(timeoutMsg)
}

func (r *TestRunner) Start() error {
	fmt.Println("  Starting container with extension config...")

	// Build shared_preload_libraries based on flavor
	// These extensions require preloading before they can be used
	// Note: We only include extensions that are guaranteed to be in all images
	sharedLibs := ""
	if includesMinimal(r.flavor) {
		sharedLibs = "spock,snowflake,lolor"
	}
	if includesStandard(r.flavor) {
		sharedLibs = "spock,snowflake,lolor,pgaudit,supautils,pg_cron"
		// TEMPORARY: see hasTokenizerBM25. Preloading an extension the image
		// does not ship stops the postmaster from starting at all.
		if hasTokenizerBM25 {
			sharedLibs += ",pg_tokenizer"
		}
	}
	// pg_duckdb and coldfront install hooks at postmaster start. The image's own
	// entrypoint already passes them, but the -c built below is appended after it
	// and would otherwise replace the value.
	if r.flavor == "coldfront" {
		sharedLibs += ",pg_duckdb,coldfront"
	}

	// Build postgres command with required configuration
	// Note: We pass these as postgres arguments, which the entrypoint will handle
	cmd := []string{
		"postgres",
		"-c", fmt.Sprintf("shared_preload_libraries=%s", sharedLibs),
		"-c", "wal_level=logical",
		"-c", "track_commit_timestamp=on",
		"-c", "max_replication_slots=10",
		"-c", "max_wal_senders=10",
	}
	// snowflake.node exists only once that extension is preloaded; passing it to
	// the bare server makes the postmaster refuse to start.
	if includesMinimal(r.flavor) {
		cmd = append(cmd, "-c", "snowflake.node=1", "-c", "lolor.node=1")
	}
	if includesStandard(r.flavor) {
		// pg_cron only ever installs into the one database this names,
		// and refuses CREATE EXTENSION anywhere else.
		cmd = append(cmd, "-c", "cron.database_name=testdb", "-c", "cron.use_background_workers=on")
	}

	resp, err := r.cli.ContainerCreate(r.ctx, &container.Config{
		Image: r.image,
		Env: []string{
			"POSTGRES_PASSWORD=testpassword",
			"POSTGRES_USER=postgres",
			"POSTGRES_DB=testdb",
		},
		Cmd: cmd,
	}, &container.HostConfig{}, nil, nil, "")
	if err != nil {
		return fmt.Errorf("error creating container: %w", err)
	}
	r.containerID = resp.ID
	fmt.Printf("Container created: %s\n", r.containerID[:12])

	// Track if we've successfully started to avoid double cleanup
	started := false
	defer func() {
		// If Start() fails after container creation, clean up the container
		if !started && r.containerID != "" {
			r.cleanupContainer()
		}
	}()

	if err := r.cli.ContainerStart(r.ctx, r.containerID, container.StartOptions{}); err != nil {
		return fmt.Errorf("error starting container: %w", err)
	}
	fmt.Println("Container started")

	// Wait for PostgreSQL to be ready
	fmt.Println("Waiting for PostgreSQL to be ready...")
	if err := r.waitForPostgres(60 * time.Second); err != nil {
		return fmt.Errorf("postgres failed to start: %w", err)
	}
	fmt.Println("PostgreSQL is ready!")
	fmt.Println()

	// Mark as successfully started so defer won't clean up
	started = true
	return nil
}

func (r *TestRunner) waitForPostgres(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		// First check if pg_isready succeeds
		exitCode, _, err := r.exec("pg_isready -U postgres")
		if err == nil && exitCode == 0 {
			// Then verify we can actually connect and query
			exitCode, _, err := r.exec("psql -U postgres -d testdb -t -A -c 'SELECT 1'")
			if err == nil && exitCode == 0 {
				// Give PostgreSQL a short grace period even after a successful readiness check.
				// Although pg_isready and a trivial SELECT can succeed, background workers,
				// extensions, and internal caches may still be initializing. This delay helps
				// ensure a stable database state and reduces test flakiness in subsequent
				// operations that depend on a fully-initialized instance.
				time.Sleep(postgresStabilizationPeriod)
				return nil
			}
		}
		time.Sleep(1 * time.Second)
	}
	return fmt.Errorf("timeout waiting for PostgreSQL to be ready")
}

// cleanupContainer removes a container, attempting to stop it first if it's running
func (r *TestRunner) cleanupContainer() {
	if r.containerID == "" {
		return
	}

	// Try to stop the container first (ignore errors if it's not running)
	_ = r.cli.ContainerStop(r.ctx, r.containerID, container.StopOptions{})

	// Remove the container
	if err := r.cli.ContainerRemove(r.ctx, r.containerID, container.RemoveOptions{}); err != nil {
		log.Printf("Error removing container: %v", err)
	}
}

func (r *TestRunner) Cleanup() {
	fmt.Println()
	fmt.Println("Cleaning up...")

	if r.containerID == "" {
		return
	}

	if err := r.cli.ContainerStop(r.ctx, r.containerID, container.StopOptions{}); err != nil {
		log.Printf("Error stopping container: %v", err)
	} else {
		fmt.Println("Container stopped")
	}

	if err := r.cli.ContainerRemove(r.ctx, r.containerID, container.RemoveOptions{}); err != nil {
		log.Printf("Error removing container: %v", err)
	} else {
		fmt.Println("Container removed")
	}
}

type commandParser struct {
	args          []string
	current       strings.Builder
	inSingleQuote bool
	inDoubleQuote bool
}

func (p *commandParser) flush() {
	if p.current.Len() > 0 {
		p.args = append(p.args, p.current.String())
		p.current.Reset()
	}
}

func (p *commandParser) processChar(char rune) {
	switch char {
	case '\'':
		if !p.inDoubleQuote {
			p.inSingleQuote = !p.inSingleQuote
		} else {
			p.current.WriteRune(char)
		}
	case '"':
		if !p.inSingleQuote {
			p.inDoubleQuote = !p.inDoubleQuote
		} else {
			p.current.WriteRune(char)
		}
	case ' ':
		if p.inSingleQuote || p.inDoubleQuote {
			p.current.WriteRune(char)
		} else {
			p.flush()
		}
	default:
		p.current.WriteRune(char)
	}
}

// parseCommand safely parses a command string into command and arguments.
// This prevents command injection by avoiding shell interpretation.
func parseCommand(cmd string) []string {
	p := &commandParser{}
	for _, char := range cmd {
		p.processChar(char)
	}
	p.flush()
	if len(p.args) == 0 {
		return nil
	}
	return p.args
}

func (r *TestRunner) exec(cmd string) (int, string, error) {
	// Check if container is still running
	inspect, err := r.cli.ContainerInspect(r.ctx, r.containerID)
	if err != nil {
		return -1, "", fmt.Errorf("error inspecting container: %w", err)
	}
	if !inspect.State.Running {
		return -1, "", fmt.Errorf("container is not running (status: %s)", inspect.State.Status)
	}

	// Parse command string safely to avoid command injection
	// This prevents shell interpretation of the command string
	cmdArgs := parseCommand(cmd)
	if len(cmdArgs) == 0 {
		return -1, "", fmt.Errorf("empty command")
	}

	return execInContainer(r.cli, r.ctx, r.containerID, cmdArgs)
}

// execInContainer runs an already-parsed argv in a container and returns its
// exit code with stdout and stderr interleaved.
func execInContainer(cli *client.Client, ctx context.Context, containerID string, cmdArgs []string) (int, string, error) {
	execID, err := cli.ContainerExecCreate(ctx, containerID, container.ExecOptions{
		Cmd:          cmdArgs,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return -1, "", fmt.Errorf("error creating exec: %w", err)
	}

	resp, err := cli.ContainerExecAttach(ctx, execID.ID, container.ExecAttachOptions{})
	if err != nil {
		return -1, "", fmt.Errorf("error attaching to exec: %w", err)
	}
	defer resp.Close()

	var outputBuf bytes.Buffer
	if _, err := stdcopy.StdCopy(&outputBuf, &outputBuf, resp.Reader); err != nil {
		return -1, "", fmt.Errorf("error copying output: %w", err)
	}

	inspectResp, err := cli.ContainerExecInspect(ctx, execID.ID)
	if err != nil {
		return -1, "", fmt.Errorf("error inspecting exec: %w", err)
	}

	return inspectResp.ExitCode, outputBuf.String(), nil
}

func (r *TestRunner) RunTests(tests []Test) int {
	errorCount := 0

	for _, test := range tests {
		// Skip standard-only tests for minimal flavor
		if test.MinimalOnly && !includesMinimal(r.flavor) {
			continue
		}
		if test.StandardOnly && !includesStandard(r.flavor) {
			continue
		}
		if test.ColdfrontOnly && r.flavor != "coldfront" {
			continue
		}
		if test.TokenizerBM25Only && !hasTokenizerBM25 {
			continue
		}

		fmt.Printf("  %-55s ", test.Name)

		exitCode, output, err := r.exec(test.Cmd)
		if err != nil {
			errorCount++
			fmt.Println("❌")
			log.Printf("    Error executing command: %v", err)
			continue
		}

		if err := test.ExpectedOutput(exitCode, output); err != nil {
			errorCount++
			fmt.Println("❌")
			log.Printf("    Command: %s", test.Cmd)
			log.Printf("    Error: %v", err)
			log.Printf("    Output: %s", strings.TrimSpace(output))
		} else {
			fmt.Println("✅")
		}
	}

	return errorCount
}

func buildTestSuite(spockMajor string) []Test {
	tests := []Test{}
	tests = append(tests, getPostgreSQLTests()...)
	tests = append(tests, getCommonExtensionTests()...)
	// Runs after getCommonExtensionTests, which creates the spock extension.
	tests = append(tests, getSpockVersionTests(spockMajor)...)
	tests = append(tests, getStandardOnlyTests()...)
	tests = append(tests, getColdfrontTests()...)
	tests = append(tests, getPostQuantumTLSTests()...)
	return tests
}

// pqTLSDir holds the throwaway certificate the post-quantum TLS tests use.
const pqTLSDir = "/tmp/pq-tls"

// pqSSLGroups is the ssl_groups default the PostgreSQL 18 and later images set:
// the hybrid post-quantum group first, then the classical ones.
const pqSSLGroups = "X25519MLKEM768:X25519:prime256v1"

// pqTLSCert creates a self-signed certificate and key in pqTLSDir.
const pqTLSCert = "mkdir -p " + pqTLSDir + " && openssl req -x509 -newkey ec " +
	"-pkeyopt ec_paramgen_curve:P-256 -nodes -subj /CN=localhost -days 1 " +
	"-keyout " + pqTLSDir + "/key -out " + pqTLSDir + "/cert 2>/dev/null && " +
	"chmod 600 " + pqTLSDir + "/key"

// getPostQuantumTLSTests checks that the image offers hybrid post-quantum key
// exchange (X25519MLKEM768) by default. The client checks use servers that
// accept only that group, so a client that does not offer it fails the
// handshake.
//
// Every image is checked through OpenSSL's defaults, which libpq uses as they
// are. Only PostgreSQL 18 and later servers can offer the group (through
// ssl_groups; ssl_ecdh_curve takes one classical curve), so the libpq
// connection itself is checked there, along with the image's ssl_groups
// default and the classical fallback it keeps.
func getPostQuantumTLSTests() []Test {
	tests := []Test{
		{
			Name:           "crypto policy is DEFAULT:PQ",
			Cmd:            "update-crypto-policies --show",
			ExpectedOutput: expectTrimmed("DEFAULT:PQ"),
		},
		{
			// libpq links the libssl from openssl-libs, which the hybrid
			// group needs at 3.5 or later.
			Name:           "OpenSSL library is 3.5 or later",
			Cmd:            "rpm -q --qf '%{VERSION}' openssl-libs",
			ExpectedOutput: expectMinVersion(3, 5),
		},
		{
			Name: "OpenSSL client offers X25519MLKEM768 by default",
			Cmd: "bash -c '" + pqTLSCert + " || exit 1; " +
				"openssl s_server -quiet -accept 127.0.0.1:44330 -groups X25519MLKEM768 " +
				"-cert " + pqTLSDir + "/cert -key " + pqTLSDir + "/key >/dev/null 2>&1 & " +
				"for i in 1 2 3 4 5 6 7 8 9 10; do " +
				"out=$(echo | openssl s_client -connect 127.0.0.1:44330 -brief 2>&1); " +
				"case $out in *\"group: X25519MLKEM768\"*) break;; esac; sleep 1; done; " +
				// Reap s_server before exiting: postgres is PID 1 here, and
				// an orphan it does not know about dying looks like a crash.
				"kill $! 2>/dev/null; wait $! 2>/dev/null; echo \"$out\"'",
			ExpectedOutput: expectContains("Negotiated TLS1.3 group: X25519MLKEM768"),
		},
	}

	if pgMajor >= 18 {
		set := func(name, value string) string {
			return ` -c "ALTER SYSTEM SET ` + name + ` = \"` + value + `\""`
		}
		reset := func(name string) string { return ` -c "ALTER SYSTEM RESET ` + name + `"` }
		tests = append(tests, Test{
			Name: "libpq negotiates X25519MLKEM768 with the server",
			Cmd: "bash -c '" + pqTLSCert + " && " +
				"psql -U postgres -d testdb -q" +
				set("ssl_cert_file", pqTLSDir+"/cert") + set("ssl_key_file", pqTLSDir+"/key") +
				set("ssl_groups", "X25519MLKEM768") + ` -c "ALTER SYSTEM SET ssl = on"` +
				` -c "SELECT pg_reload_conf()" >/dev/null && sleep 1; ` +
				`PGPASSWORD=testpassword psql "host=127.0.0.1 user=postgres dbname=testdb sslmode=require" ` +
				`-Atc "SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()"; rc=$?; ` +
				"psql -U postgres -d testdb -q" + reset("ssl") + reset("ssl_groups") +
				reset("ssl_cert_file") + reset("ssl_key_file") +
				` -c "SELECT pg_reload_conf()" >/dev/null; exit $rc'`,
			ExpectedOutput: expectTrimmed("t"),
		}, Test{
			Name:           "server ssl_groups defaults to " + pqSSLGroups,
			Cmd:            `psql -U postgres -d testdb -Atc "SHOW ssl_groups"`,
			ExpectedOutput: expectTrimmed(pqSSLGroups),
		}, Test{
			// With ssl on and ssl_groups left at the image default, a client
			// offering only the hybrid group and one offering only X25519
			// must both complete the handshake, each on its own group.
			Name: "server's default ssl_groups serves hybrid and classical clients",
			Cmd: "bash -c '" + pqTLSCert + " && " +
				"psql -U postgres -d testdb -q" +
				set("ssl_cert_file", pqTLSDir+"/cert") + set("ssl_key_file", pqTLSDir+"/key") +
				` -c "ALTER SYSTEM SET ssl = on" -c "SELECT pg_reload_conf()" >/dev/null && sleep 1; ` +
				"for g in X25519MLKEM768 X25519; do echo | openssl s_client -starttls postgres " +
				"-connect 127.0.0.1:5432 -groups $g 2>&1 | grep -E \"Negotiated TLS1.3 group|Peer Temp Key\"; done; " +
				"psql -U postgres -d testdb -q" + reset("ssl") +
				reset("ssl_cert_file") + reset("ssl_key_file") +
				` -c "SELECT pg_reload_conf()" >/dev/null'`,
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				for _, want := range []string{
					"Negotiated TLS1.3 group: X25519MLKEM768",
					"Peer Temp Key: X25519,",
				} {
					if !strings.Contains(output, want) {
						return fmt.Errorf("missing %q in output: %s", want, output)
					}
				}
				return nil
			},
		})
	}
	return tests
}

// getSpockVersionTests asserts that the spock extension installed in the image
// matches the major version advertised by the image tag. This distinguishes,
// for example, a spock6 image from a spock5 image, a mismatch would otherwise
// pass every other test unnoticed. Returns no tests when the expected major
// version could not be derived from the image tag.
func getSpockVersionTests(spockMajor string) []Test {
	if spockMajor == "" {
		return nil
	}
	return []Test{
		{
			Name:        fmt.Sprintf("Spock extension major version is %s", spockMajor),
			MinimalOnly: true,
			Cmd:         "psql -U postgres -d testdb -t -A -c \"SELECT extversion FROM pg_extension WHERE extname = 'spock';\"",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				version := strings.TrimSpace(output)
				if version == "" {
					return fmt.Errorf("spock extension is not installed")
				}
				if !strings.HasPrefix(version, spockMajor+".") {
					return fmt.Errorf("spock version %q does not match expected major version %s", version, spockMajor)
				}
				return nil
			},
		},
	}
}

func getPostgreSQLTests() []Test {
	return []Test{
		{
			Name: "PostgreSQL accepts connections",
			Cmd:  "psql -U postgres -d testdb -t -A -c 'SELECT 1'",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if strings.TrimSpace(output) != "1" {
					return fmt.Errorf("unexpected output: %s", output)
				}
				return nil
			},
		},
		{
			Name: "PostgreSQL version check",
			Cmd:  "psql -U postgres -d testdb -t -A -c 'SHOW server_version'",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if strings.TrimSpace(output) == "" {
					return fmt.Errorf("empty version output")
				}
				return nil
			},
		},
	}
}

func getCommonExtensionTests() []Test {
	return []Test{
		{
			Name:           "Spock extension can be created",
			MinimalOnly:    true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"CREATE EXTENSION IF NOT EXISTS spock; SELECT 1;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:        "Spock subscription table accessible",
			MinimalOnly: true,
			Cmd:         "psql -U postgres -d testdb -t -A -c \"SELECT count(*) FROM spock.subscription;\"",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if strings.TrimSpace(output) != "0" {
					return fmt.Errorf("unexpected output: %s", output)
				}
				return nil
			},
		},
		{
			Name:           "LOLOR extension can be created",
			MinimalOnly:    true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"CREATE EXTENSION IF NOT EXISTS lolor; SELECT 1;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:        "LOLOR lo_create works",
			MinimalOnly: true,
			Cmd:         "psql -U postgres -d testdb -t -A -c \"SELECT lo_create(200000);\"",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if strings.TrimSpace(output) != "200000" {
					return fmt.Errorf("unexpected output: %s (expected 200000)", output)
				}
				return nil
			},
		},
		{
			Name:           "Snowflake extension can be created",
			MinimalOnly:    true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"CREATE EXTENSION IF NOT EXISTS snowflake; SELECT 1;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:        "Snowflake ID generation works",
			MinimalOnly: true,
			Cmd:         "psql -U postgres -d testdb -t -A -c \"SELECT snowflake.nextval() > 0;\"",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if strings.TrimSpace(output) != "t" {
					return fmt.Errorf("unexpected output: %s (expected 't')", output)
				}
				return nil
			},
		},
	}
}

// rpmExtensionDir is where pgedge-coldfront-duckdb-extensions installs the
// DuckDB extension binaries. duckdb.extension_directory points here and
// duckdb.autoinstall_known_extensions is off, so a successful load proves the
// extensions are read from the read-only package path rather than fetched.
const rpmExtensionDir = "/usr/lib/pgedge/coldfront/duckdb-extensions"

// expectContains passes when the command succeeds and its output has want.
func expectContains(want string) func(int, string) error {
	return func(exitCode int, output string) error {
		if exitCode != 0 {
			return fmt.Errorf("unexpected exit code: %d", exitCode)
		}
		if !strings.Contains(output, want) {
			return fmt.Errorf("expected output containing %q, got: %s", want, strings.TrimSpace(output))
		}
		return nil
	}
}

// expectMinVersion checks that the output is a version of at least major.minor.
func expectMinVersion(major, minor int) func(int, string) error {
	return func(exitCode int, output string) error {
		if exitCode != 0 {
			return fmt.Errorf("unexpected exit code: %d", exitCode)
		}
		got := strings.TrimSpace(output)
		parts := strings.SplitN(got, ".", 3)
		if len(parts) < 2 {
			return fmt.Errorf("expected a version, got %q", got)
		}
		gotMaj, err1 := strconv.Atoi(parts[0])
		gotMin, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil {
			return fmt.Errorf("expected a version, got %q", got)
		}
		if gotMaj < major || (gotMaj == major && gotMin < minor) {
			return fmt.Errorf("expected %d.%d or later, got %s", major, minor, got)
		}
		return nil
	}
}

func expectTrimmed(want string) func(int, string) error {
	return func(exitCode int, output string) error {
		if exitCode != 0 {
			return fmt.Errorf("unexpected exit code: %d", exitCode)
		}
		if got := strings.TrimSpace(output); got != want {
			return fmt.Errorf("expected %q, got %q", want, got)
		}
		return nil
	}
}

func getColdfrontTests() []Test {
	loadAll := `SELECT duckdb.load_extension('iceberg');` +
		`SELECT duckdb.load_extension('avro');` +
		`SELECT duckdb.load_extension('azure');` +
		`SELECT duckdb.load_extension('postgres_scanner');` +
		`SELECT * FROM duckdb.query('SELECT count(*) FROM duckdb_extensions() ` +
		`WHERE loaded AND install_path LIKE ''` + rpmExtensionDir + `%''');`

	tests := []Test{
		{
			Name:           "pg_duckdb extension can be created",
			ColdfrontOnly:  true,
			Cmd:            `psql -U postgres -d testdb -t -A -c "CREATE EXTENSION IF NOT EXISTS pg_duckdb; SELECT 1;"`,
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "coldfront extension can be created",
			ColdfrontOnly:  true,
			Cmd:            `psql -U postgres -d testdb -t -A -c "CREATE EXTENSION IF NOT EXISTS coldfront CASCADE; SELECT 1;"`,
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "DuckDB executes a query",
			ColdfrontOnly:  true,
			Cmd:            `psql -U postgres -d testdb -t -A -c "SELECT * FROM duckdb.query('SELECT 42');"`,
			ExpectedOutput: expectTrimmed("42"),
		},
		{
			Name:           "duckdb.extension_directory points at the package path",
			ColdfrontOnly:  true,
			Cmd:            `psql -U postgres -d testdb -t -A -c "SHOW duckdb.extension_directory;"`,
			ExpectedOutput: expectTrimmed(rpmExtensionDir),
		},
		{
			Name:           "DuckDB extension autoinstall is disabled",
			ColdfrontOnly:  true,
			Cmd:            `psql -U postgres -d testdb -t -A -c "SHOW duckdb.autoinstall_known_extensions;"`,
			ExpectedOutput: expectTrimmed("off"),
		},
		{
			Name:          "all four DuckDB extensions load from the package path",
			ColdfrontOnly: true,
			Cmd:           `psql -U postgres -d testdb -t -A -c "` + loadAll + `"`,
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				fields := strings.Fields(strings.TrimSpace(output))
				if len(fields) == 0 || fields[len(fields)-1] != "4" {
					return fmt.Errorf("expected 4 extensions loaded from %s, got: %s", rpmExtensionDir, output)
				}
				return nil
			},
		},
	}

	if coldfrontVersion != "" {
		tests = append(tests, Test{
			Name:          fmt.Sprintf("ColdFront package version is %s", coldfrontVersion),
			ColdfrontOnly: true,
			Cmd:           `rpm -q --qf '%{VERSION}-%{RELEASE}' pgedge-coldfront`,
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				installed := strings.TrimSpace(output)
				if !coldfrontPackageMatches(installed, coldfrontVersion) {
					return fmt.Errorf("installed ColdFront %q does not match the tag's %s", installed, coldfrontVersion)
				}
				return nil
			},
		})
	}
	return tests
}

func getStandardOnlyTests() []Test {
	tests := append(getSystemStatsAndVectorTests(), getPostGISAuditBackrestTests()...)
	tests = append(tests, getSupautilsTests()...)
	return append(tests, getExtensionCustomScriptsTests()...)
}

func getSupautilsTests() []Test {
	return []Test{
		{
			// supautils is a shared_preload_libraries-only module (no CREATE EXTENSION,
			// no SQL functions/views). Its only SQL-visible evidence of a successful
			// load is the GUCs it registers in _PG_init, so we assert those exist in
			// pg_settings. This query never raises, returning 't' only when the
			// library was actually preloaded and initialized.
			Name:         "supautils is preloaded",
			StandardOnly: true,
			Cmd:          "psql -U postgres -d testdb -t -A -c \"SELECT EXISTS (SELECT 1 FROM pg_settings WHERE name LIKE 'supautils.%');\"",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if strings.TrimSpace(output) != "t" {
					return fmt.Errorf("unexpected output: %s (expected 't')", output)
				}
				return nil
			},
		},
		{
			// A registered GUC is readable via SHOW. If supautils were not loaded this
			// errors with 'unrecognized configuration parameter', so a clean exit
			// confirms the library registered its settings.
			Name:           "supautils GUC is accessible",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"SHOW supautils.reserved_roles;\"",
			ExpectedOutput: expectSuccess,
		},
	}
}

func getSystemStatsAndVectorTests() []Test {
	return []Test{
		{
			Name:           "system_stats extension can be created",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"CREATE EXTENSION IF NOT EXISTS system_stats; SELECT 1;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:         "system_stats pg_sys_os_info works",
			StandardOnly: true,
			Cmd:          "psql -U postgres -d testdb -t -A -c \"SELECT 1 FROM pg_sys_os_info();\"",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if strings.TrimSpace(output) != "1" {
					return fmt.Errorf("unexpected output: %s (expected 1)", output)
				}
				return nil
			},
		},
		{
			Name:           "pgvector extension can be created",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"CREATE EXTENSION IF NOT EXISTS vector; SELECT 1;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:         "pgvector distance calculation works",
			StandardOnly: true,
			Cmd:          "psql -U postgres -d testdb -t -A -c \"SELECT '[1,2,3]'::vector <-> '[4,5,6]'::vector;\"",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if !strings.HasPrefix(strings.TrimSpace(output), "5.196") {
					return fmt.Errorf("unexpected output: %s", output)
				}
				return nil
			},
		},
	}
}

func getPostGISAuditBackrestTests() []Test {
	return []Test{
		{
			Name:           "PostGIS extension can be created",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"CREATE EXTENSION IF NOT EXISTS postgis; SELECT 1;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:         "PostGIS ST_Distance works",
			StandardOnly: true,
			Cmd:          "psql -U postgres -d testdb -t -A -c \"SELECT ST_Distance(ST_Point(1, 1), ST_Point(4, 5));\"",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if strings.TrimSpace(output) != "5" {
					return fmt.Errorf("unexpected output: %s (expected 5)", output)
				}
				return nil
			},
		},
		{
			Name:           "pgaudit extension can be created",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"CREATE EXTENSION IF NOT EXISTS pgaudit; SELECT 1;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:         "pgBackRest is installed",
			StandardOnly: true,
			Cmd:          "pgbackrest version",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if !strings.Contains(output, "pgBackRest") {
					return fmt.Errorf("unexpected output: %s", output)
				}
				return nil
			},
		},
	}
}

func expectSuccess(exitCode int, output string) error {
	if exitCode != 0 {
		return fmt.Errorf("unexpected exit code: %d", exitCode)
	}
	return nil
}

// expectFailureContaining returns an ExpectedOutput func for a command that
// must fail (a non-zero exit from psql -c means the statement errored), with
// the error text containing want. Used for every negative case below: a
// plain non-zero exit code alone would also pass for the wrong reason (a
// typo'd role name, a connection failure), so the actual error text is
// checked too.
func expectFailureContaining(want string) func(exitCode int, output string) error {
	return func(exitCode int, output string) error {
		if exitCode == 0 {
			return fmt.Errorf("expected failure, got success: %s", output)
		}
		if !strings.Contains(output, want) {
			return fmt.Errorf("expected output containing %q, got: %s", want, output)
		}
		return nil
	}
}

// getExtensionCustomScriptsTests exercises supautils' gate and the
// extension-custom-scripts this repo ships, not just that the library
// loads: a non-superuser role installing an allowlisted extension through
// the gate, the same role refused a non-allowlisted one, and each
// extension's after-create.sql granting the database's own owner exactly
// the access it documents, in whichever schema the extension actually
// landed in, not a hardcoded one.
// privilegedExtensions is the supautils.privileged_extensions list the gate
// tests set. TEMPORARY: see hasTokenizerBM25 -- the two entries are dropped on
// a major that has no build for them, so supautils does not gate an extension
// that cannot be installed.
func privilegedExtensions() string {
	extensions := []string{
		"address_standardizer", "address_standardizer_data_us", "pg_cron",
		"postgis", "postgis_tiger_geocoder", "postgis_topology",
	}
	if hasTokenizerBM25 {
		extensions = append(extensions, "pg_tokenizer", "vchord_bm25")
	}
	sort.Strings(extensions)
	return strings.Join(extensions, ", ")
}

func getExtensionCustomScriptsTests() []Test {
	return []Test{
		{
			// Made testdb's actual owner, not just given CREATE on it: the
			// scripts under test grant to pg_database_owner, a predefined
			// role whose membership tracks whoever currently owns the
			// database, and testdb starts out owned by postgres, a
			// superuser that bypasses every ACL check regardless of what
			// gets granted. Without this, checking pg_database_owner's
			// access would really be checking postgres's, which proves
			// nothing.
			Name:           "create the non-superuser role the gate tests connect as",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"CREATE ROLE gate_test_role LOGIN NOSUPERUSER; ALTER DATABASE testdb OWNER TO gate_test_role; ALTER ROLE gate_test_role SET session_preload_libraries = 'supautils';\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "configure supautils.privileged_role",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"ALTER SYSTEM SET supautils.privileged_role = 'gate_test_role';\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "configure supautils.superuser",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"ALTER SYSTEM SET supautils.superuser = 'postgres';\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "configure supautils.privileged_extensions",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"ALTER SYSTEM SET supautils.privileged_extensions = '" + privilegedExtensions() + "';\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "configure supautils.extension_custom_scripts_path",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"ALTER SYSTEM SET supautils.extension_custom_scripts_path = '/etc/pgedge/extension-custom-scripts';\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "reload for the new supautils settings to take effect",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"SELECT pg_reload_conf();\"",
			ExpectedOutput: expectSuccess,
		},
		{
			// dblink is untrusted and not on the allowlist configured above:
			// the gate must refuse it for a non-superuser role the same way
			// Postgres core would refuse any untrusted extension.
			Name:           "gate refuses a non-allowlisted extension",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"CREATE EXTENSION dblink;\"",
			ExpectedOutput: expectFailureContaining("Must be superuser"),
		},
		{
			// address_standardizer is a dependency address_standardizer_data_us
			// needs installed first; both are on the allowlist configured above.
			Name:           "gate installs address_standardizer_data_us, an allowlisted extension",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"CREATE EXTENSION address_standardizer; CREATE EXTENSION address_standardizer_data_us;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			// Confirms after-create.sql actually ran and granted access,
			// not just that the extension installed: gate_test_role has no
			// grant of its own on these tables, only what the script gave
			// pg_database_owner, which gate_test_role belongs to by owning
			// testdb (see the role-creation step above). Runs the real
			// query, not a has_table_privilege check: that check only
			// covers the table-level grant, missing a separate, real bug
			// this exact test caught once already, a table grant with no
			// matching schema USAGE, which fails at query time despite
			// has_table_privilege reporting true.
			Name:           "address_standardizer_data_us after-create.sql granted access",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"SELECT count(*) FROM us_lex;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			// Reproduces the case the schema lookup in after-create.sql
			// exists for: an explicit SCHEMA clause lands the tables
			// somewhere other than public, and the grant must still land
			// on the actual schema, not a hardcoded one.
			Name:           "address_standardizer_data_us after-create.sql follows an explicit SCHEMA clause",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"CREATE SCHEMA relocated_gis; DROP EXTENSION address_standardizer_data_us; DROP EXTENSION address_standardizer;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "reinstall address_standardizer_data_us into the relocated schema",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"CREATE EXTENSION address_standardizer SCHEMA relocated_gis; CREATE EXTENSION address_standardizer_data_us SCHEMA relocated_gis;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			// Real query again, for the same reason as the default-schema
			// case above, and specifically the one where a missing schema
			// USAGE grant would actually surface: public grants USAGE to
			// PUBLIC by default, so the default-schema case would have
			// passed even without it, this relocated schema has no such
			// default and only passes if the script's own USAGE grant
			// worked.
			Name:           "address_standardizer_data_us after-create.sql found the relocated schema",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"SELECT count(*) FROM relocated_gis.us_lex;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "gate installs pg_cron",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"CREATE EXTENSION pg_cron;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			// pg_cron's after-create.sql grants USAGE + SELECT only, no
			// ownership: schedule() writes to cron.job through pg_cron's
			// own internal code, not a caller-privileged INSERT, so
			// SELECT is enough for the database's owner to schedule its
			// own jobs directly.
			Name:           "pg_cron after-create.sql lets the owner schedule its own job",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"SELECT cron.schedule('probe', '* * * * *', 'SELECT 1');\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:         "pg_cron after-create.sql lets the owner list its own job",
			StandardOnly: true,
			Cmd:          "psql -U gate_test_role -d testdb -t -A -c \"SELECT jobname FROM cron.job WHERE jobname = 'probe';\"",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if strings.TrimSpace(output) != "probe" {
					return fmt.Errorf("expected to see the scheduled job, got: %s", output)
				}
				return nil
			},
		},
		{
			// Calling schedule() again with the same job name updates the
			// job in place: same jobid, new schedule and command. That is
			// how the owner changes a job, since alter_job() stays revoked.
			Name:         "pg_cron after-create.sql lets the owner change its own job by name",
			StandardOnly: true,
			Cmd:          "psql -U gate_test_role -d testdb -t -A -c \"SELECT cron.schedule('probe', '*/5 * * * *', 'SELECT 2');\" -c \"SELECT count(*), min(schedule), min(command) FROM cron.job WHERE jobname = 'probe';\"",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if !strings.Contains(output, "1|*/5 * * * *|SELECT 2") {
					return fmt.Errorf("expected the one job updated in place, got: %s", output)
				}
				return nil
			},
		},
		{
			// alter_job() can move a job to another database the owner
			// has CONNECT on, which pg_cron's workers reach without going
			// through pg_hba.conf, so it stays revoked from PUBLIC the
			// way pg_cron leaves it at install time.
			Name:           "pg_cron after-create.sql refuses alter_job()",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"SELECT cron.alter_job((SELECT jobid FROM cron.job WHERE jobname = 'probe'), database => 'postgres');\"",
			ExpectedOutput: expectFailureContaining("permission denied for function alter_job"),
		},
		{
			// schedule_in_database() stays revoked for the same reason,
			// so a job always runs in the database that scheduled it.
			Name:           "pg_cron after-create.sql refuses schedule_in_database()",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"SELECT cron.schedule_in_database('probe_other_db', '* * * * *', 'SELECT 1', 'postgres');\"",
			ExpectedOutput: expectFailureContaining("permission denied for function schedule_in_database"),
		},
		{
			Name:         "pg_cron after-create.sql lets the owner unschedule its own job",
			StandardOnly: true,
			Cmd:          "psql -U gate_test_role -d testdb -t -A -c \"SELECT cron.unschedule('probe');\"",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if strings.TrimSpace(output) != "t" {
					return fmt.Errorf("expected the job to be unscheduled, got: %s", output)
				}
				return nil
			},
		},
		{
			// The thing SELECT-only deliberately does not allow: a raw
			// write against cron.job. No ownership, no write path.
			Name:           "pg_cron after-create.sql refuses a raw write to cron.job",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"INSERT INTO cron.job (schedule, command, nodename, nodeport, database, username) VALUES ('* * * * *', 'SELECT 1', 'localhost', 5432, 'testdb', 'postgres');\"",
			ExpectedOutput: expectFailureContaining("permission denied for table job"),
		},
		{
			Name:              "gate installs pg_tokenizer",
			StandardOnly:      true,
			Cmd:               "psql -U gate_test_role -d testdb -t -A -c \"CREATE EXTENSION pg_tokenizer;\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			// Real query against a real table in tokenizer_catalog, the
			// same reasoning as address_standardizer_data_us above: a
			// table grant with no matching schema USAGE fails here even
			// though has_table_privilege would report true.
			Name:              "pg_tokenizer after-create.sql granted access to tokenizer_catalog",
			StandardOnly:      true,
			Cmd:               "psql -U gate_test_role -d testdb -t -A -c \"SELECT count(*) FROM tokenizer_catalog.tokenizer;\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			// The configuration functions run as the caller and write the
			// catalog tables with ordinary DML, so EXECUTE alone is not
			// enough: each create_* call below fails with "permission
			// denied for table ..." unless after-create.sql also grants
			// the owner INSERT, UPDATE, and DELETE on those tables. The
			// tokenizer is left in place for the third-party role's
			// tokenize() case below, and dropped after it.
			Name:              "pg_tokenizer after-create.sql lets the owner create a text analyzer",
			StandardOnly:      true,
			Cmd:               "psql -U gate_test_role -d testdb -t -A -c \"SELECT tokenizer_catalog.create_text_analyzer('probe_analyzer', $$ pre_tokenizer = 'unicode_segmentation' $$);\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			Name:              "pg_tokenizer after-create.sql lets the owner create a tokenizer",
			StandardOnly:      true,
			Cmd:               "psql -U gate_test_role -d testdb -t -A -c \"SELECT tokenizer_catalog.create_tokenizer('probe_tokenizer', $$ model = 'bert_base_uncased' $$);\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			Name:              "pg_tokenizer after-create.sql lets the owner create a stopword list",
			StandardOnly:      true,
			Cmd:               "psql -U gate_test_role -d testdb -t -A -c \"SELECT tokenizer_catalog.create_stopwords('probe_stopwords', E'it\\nis\\na');\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			Name:              "pg_tokenizer after-create.sql lets the owner create a synonym list",
			StandardOnly:      true,
			Cmd:               "psql -U gate_test_role -d testdb -t -A -c \"SELECT tokenizer_catalog.create_synonym('probe_synonyms', 'pgsql postgres postgresql');\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			// A superuser adding a table to tokenizer_catalog after
			// install, as an extension upgrade would: the default
			// privileges after-create.sql sets give the owner write
			// access to it without the script being run again.
			Name:              "pg_tokenizer after-create.sql default privileges cover a table added later",
			StandardOnly:      true,
			Cmd:               "psql -U postgres -d testdb -t -A -c \"CREATE TABLE tokenizer_catalog.probe_added_later(id int);\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			Name:              "pg_tokenizer after-create.sql lets the owner write a table added later",
			StandardOnly:      true,
			Cmd:               "psql -U gate_test_role -d testdb -t -A -c \"INSERT INTO tokenizer_catalog.probe_added_later VALUES (1); UPDATE tokenizer_catalog.probe_added_later SET id = 2; DELETE FROM tokenizer_catalog.probe_added_later;\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			Name:              "gate installs vchord_bm25",
			StandardOnly:      true,
			Cmd:               "psql -U gate_test_role -d testdb -t -A -c \"CREATE EXTENSION vchord_bm25;\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			// bm25_catalog holds only the bm25vector type and its support
			// functions, no tables: declaring a column of that type is
			// the real thing the database's owner needs USAGE on the
			// schema for.
			Name:              "vchord_bm25 after-create.sql granted access to bm25_catalog",
			StandardOnly:      true,
			Cmd:               "psql -U gate_test_role -d testdb -t -A -c \"CREATE TABLE bm25_probe(id int, v bm25_catalog.bm25vector);\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			// The earlier, unrelated common extension test already
			// installed postgis as postgres directly, before the gate
			// was configured. Drop it so the gate genuinely installs it
			// below, the same reset pattern used for
			// address_standardizer_data_us above.
			Name:           "reset: drop postgis installed by the earlier common test",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"DROP EXTENSION IF EXISTS postgis CASCADE;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			// postgis_tiger_geocoder and postgis_topology both depend on
			// postgis; installed here as the gated role, the same as any
			// other allowlisted extension.
			Name:           "gate installs postgis",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"CREATE EXTENSION postgis;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "gate installs postgis_tiger_geocoder",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"CREATE EXTENSION postgis_tiger_geocoder CASCADE;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			// Real query against a real table in tiger, created at
			// CREATE EXTENSION time, the same reasoning as
			// address_standardizer_data_us and pg_tokenizer above.
			Name:           "postgis_tiger_geocoder after-create.sql granted access to tiger",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"SELECT count(*) FROM tiger.county;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "gate installs postgis_topology",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"CREATE EXTENSION postgis_topology;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			// Every gated extension with a script is installed by now.
			// None of their tables may be owned by the database's owner:
			// a table's owner can attach a trigger to it, and the trigger
			// runs as whoever writes the table next. When topology.layer
			// was handed to pg_database_owner, a trigger the owner put
			// there ran as any superuser who later called
			// AddTopoGeometryColumn(), which was enough to create a
			// SUPERUSER role. pg_has_role() counts objects owned through
			// membership too, which is how pg_database_owner's own
			// objects show up here.
			Name:         "no extension table is owned by the database's owner",
			StandardOnly: true,
			Cmd:          "psql -U postgres -d testdb -t -A -c \"SELECT count(*) FROM pg_class c JOIN pg_depend d ON d.objid = c.oid AND d.classid = 'pg_class'::regclass AND d.deptype = 'e' WHERE pg_has_role('gate_test_role', c.relowner, 'USAGE');\"",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if strings.TrimSpace(output) != "0" {
					return fmt.Errorf("expected no extension tables owned by the database's owner, got: %s", output)
				}
				return nil
			},
		},
		{
			// postgis_topology's functions run as the caller and write
			// topology.topology and topology.layer with ordinary
			// ACL-checked DML, unlike pg_cron's. The DML grants in
			// after-create.sql are what let the owner run the lifecycle
			// below; the tables themselves stay owned by the installing
			// superuser.
			Name:           "postgis_topology after-create.sql lets the owner create a topology",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"SELECT topology.CreateTopology('probe_topo', 4326);\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "postgis_topology after-create.sql lets the owner register a layer",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"CREATE TABLE probe_feat(id serial primary key); SELECT topology.AddTopoGeometryColumn('probe_topo', 'public', 'probe_feat', 'g', 'POLYGON');\"",
			ExpectedOutput: expectSuccess,
		},
		{
			// The one call in the lifecycle the owner cannot make, by
			// design: RenameTopoGeometryColumn() runs ALTER TABLE
			// topology.layer DISABLE/ENABLE TRIGGER, which needs
			// ownership of the table, and after-create.sql deliberately
			// leaves that with the installing superuser. Checks the
			// error text so this cannot pass for an unrelated reason.
			Name:           "postgis_topology after-create.sql does not let the owner rename a layer column",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"SELECT topology.RenameTopoGeometryColumn('probe_feat', 'g', 'g2');\"",
			ExpectedOutput: expectFailureContaining("must be owner of table layer"),
		},
		{
			Name:           "postgis_topology after-create.sql lets the owner rename a topology",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"SELECT topology.RenameTopology('probe_topo', 'probe_topo2');\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "postgis_topology after-create.sql lets the owner drop a layer",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"SELECT topology.DropTopoGeometryColumn('public', 'probe_feat', 'g');\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "postgis_topology after-create.sql lets the owner drop a topology",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"SELECT topology.DropTopology('probe_topo2');\"",
			ExpectedOutput: expectSuccess,
		},
		{
			// A role the database's owner creates itself, not the
			// owner and not a member of pg_database_owner: none of the
			// grants above reach it through membership at all, so this
			// is what actually proves the PUBLIC grant, not just that
			// pg_database_owner has access.
			Name:           "create a third-party role the owner does not control access through",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"CREATE ROLE reporting_role LOGIN NOSUPERUSER;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			// pg_database_owner's own grant carries no GRANT OPTION,
			// so the owner has no way to pass this on by hand either;
			// confirms that silent no-op rather than assuming it.
			Name:         "owner re-granting schema access by hand is a silent no-op",
			StandardOnly: true,
			Cmd:          "psql -U gate_test_role -d testdb -t -A -c \"GRANT USAGE ON SCHEMA tiger TO reporting_role;\" 2>&1",
			ExpectedOutput: func(exitCode int, output string) error {
				if exitCode != 0 {
					return fmt.Errorf("unexpected exit code: %d", exitCode)
				}
				if !strings.Contains(output, "no privileges were granted") {
					return fmt.Errorf("expected a no-op warning, got: %s", output)
				}
				return nil
			},
		},
		{
			// Reads relocated_gis.us_lex, not the bare table name: an
			// earlier test in this suite already relocated
			// address_standardizer_data_us there via an explicit
			// SCHEMA clause.
			Name:           "third-party role reaches address_standardizer_data_us via PUBLIC",
			StandardOnly:   true,
			Cmd:            "psql -U reporting_role -d testdb -t -A -c \"SELECT count(*) FROM relocated_gis.us_lex;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "third-party role reaches postgis_tiger_geocoder via PUBLIC",
			StandardOnly:   true,
			Cmd:            "psql -U reporting_role -d testdb -t -A -c \"SELECT normalize_address('1 Devonshire Pl, Boston, MA 02109');\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:              "third-party role reaches vchord_bm25/pg_tokenizer via PUBLIC",
			StandardOnly:      true,
			Cmd:               "psql -U reporting_role -d testdb -t -A -c \"SELECT pg_typeof('{1:1}'::bm25_catalog.bm25vector); SELECT count(*) FROM tokenizer_catalog.tokenizer;\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			// The write side stays pg_database_owner-only regardless
			// of the PUBLIC read grant above.
			Name:              "third-party role still refused a tokenizer_catalog write",
			StandardOnly:      true,
			Cmd:               "psql -U reporting_role -d testdb -t -A -c \"INSERT INTO tokenizer_catalog.tokenizer(name) VALUES ('probe');\"",
			ExpectedOutput:    expectFailureContaining("permission denied for table tokenizer"),
			TokenizerBM25Only: true,
		},
		{
			// Schema USAGE makes every function in tokenizer_catalog
			// resolvable, and Postgres grants EXECUTE on new functions
			// to PUBLIC by default, so without this REVOKE a
			// third-party role could reach config-parsing/model-loading
			// functions that were never meant to be public, none of
			// them SECURITY DEFINER, but still real work running before
			// any table-ACL check fires. Confirmed cleanly refused at
			// the function call itself now, not at some later step.
			Name:              "third-party role refused the tokenizer_catalog config-management functions",
			StandardOnly:      true,
			Cmd:               "psql -U reporting_role -d testdb -t -A -c \"SELECT tokenizer_catalog.create_tokenizer('probe', 'x');\"",
			ExpectedOutput:    expectFailureContaining("permission denied for function create_tokenizer"),
			TokenizerBM25Only: true,
		},
		{
			// A model function parses its configuration and loads a model
			// before it writes anything, so refusing it at EXECUTE, not at
			// the table write, is what keeps that work from running.
			Name:              "third-party role refused the tokenizer_catalog model functions",
			StandardOnly:      true,
			Cmd:               "psql -U reporting_role -d testdb -t -A -c \"SELECT tokenizer_catalog.create_huggingface_model('probe', 'x');\"",
			ExpectedOutput:    expectFailureContaining("permission denied for function create_huggingface_model"),
			TokenizerBM25Only: true,
		},
		{
			// The three functions the read-only use case actually
			// needs stay PUBLIC-executable: tokenize() and
			// apply_text_analyzer() to process text against an
			// existing configuration, list_preload_models() to see
			// what's available.
			Name:              "third-party role keeps the read-only tokenizer_catalog functions",
			StandardOnly:      true,
			Cmd:               "psql -U reporting_role -d testdb -t -A -c \"SELECT tokenizer_catalog.list_preload_models();\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			// Against the tokenizer and text analyzer the owner created
			// above: the configuration the owner manages is usable by
			// every role, not only readable.
			Name:              "third-party role uses the owner's tokenizer and text analyzer",
			StandardOnly:      true,
			Cmd:               "psql -U reporting_role -d testdb -t -A -c \"SELECT tokenizer_catalog.tokenize('PostgreSQL is great', 'probe_tokenizer'); SELECT tokenizer_catalog.apply_text_analyzer('PostgreSQL is great', 'probe_analyzer');\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			// pg_cron is deliberately not part of this fix: cron.job is
			// already scoped per username by its own row-level security
			// policy, a PUBLIC grant here would not change what a
			// third-party role can see or do with it.
			Name:           "third-party role still has no path into pg_cron",
			StandardOnly:   true,
			Cmd:            "psql -U reporting_role -d testdb -t -A -c \"SELECT cron.schedule('probe', '* * * * *', 'SELECT 1');\"",
			ExpectedOutput: expectFailureContaining("permission denied for schema cron"),
		},
		{
			// Dropped only now, after the third-party role's tokenize()
			// case above has used them.
			Name:              "pg_tokenizer after-create.sql lets the owner drop what it created",
			StandardOnly:      true,
			Cmd:               "psql -U gate_test_role -d testdb -t -A -c \"SELECT tokenizer_catalog.drop_synonym('probe_synonyms'); SELECT tokenizer_catalog.drop_stopwords('probe_stopwords'); SELECT tokenizer_catalog.drop_tokenizer('probe_tokenizer'); SELECT tokenizer_catalog.drop_text_analyzer('probe_analyzer');\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			// The reason every script grants to pg_database_owner rather
			// than to a named role: the grants follow the database to a
			// new owner, and the old owner loses them, without any
			// script running again. Runs last, since every case above
			// connects as gate_test_role expecting it to own testdb.
			Name:           "reassign testdb to a new owner",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"CREATE ROLE new_owner_role LOGIN NOSUPERUSER; ALTER DATABASE testdb OWNER TO new_owner_role;\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:              "new owner inherits the grants after-create.sql gave pg_database_owner",
			StandardOnly:      true,
			Cmd:               "psql -U new_owner_role -d testdb -t -A -c \"SELECT tokenizer_catalog.create_tokenizer('probe_reassigned', $$ model = 'bert_base_uncased' $$); SELECT tokenizer_catalog.drop_tokenizer('probe_reassigned');\"",
			ExpectedOutput:    expectSuccess,
			TokenizerBM25Only: true,
		},
		{
			Name:              "former owner loses the grants after-create.sql gave pg_database_owner",
			StandardOnly:      true,
			Cmd:               "psql -U gate_test_role -d testdb -t -A -c \"SELECT tokenizer_catalog.create_tokenizer('probe_reassigned', $$ model = 'bert_base_uncased' $$);\"",
			ExpectedOutput:    expectFailureContaining("permission denied for function create_tokenizer"),
			TokenizerBM25Only: true,
		},
		{
			// The same transfer checked through postgis_topology, which
			// every standard image ships, so a major without pg_tokenizer
			// still covers it. CreateTopology() runs as the caller and
			// writes topology.topology through the after-create.sql grant.
			Name:           "new owner inherits the postgis_topology grants after-create.sql gave pg_database_owner",
			StandardOnly:   true,
			Cmd:            "psql -U new_owner_role -d testdb -t -A -c \"SELECT topology.CreateTopology('probe_reassigned_topo', 4326); SELECT topology.DropTopology('probe_reassigned_topo');\"",
			ExpectedOutput: expectSuccess,
		},
		{
			Name:           "former owner loses the postgis_topology grants after-create.sql gave pg_database_owner",
			StandardOnly:   true,
			Cmd:            "psql -U gate_test_role -d testdb -t -A -c \"INSERT INTO topology.topology (name, srid, precision, hasz) VALUES ('probe_former_owner', 4326, 0, false);\"",
			ExpectedOutput: expectFailureContaining("permission denied for table topology"),
		},
		{
			// The INSERT probe above cannot see a stale UPDATE or DELETE
			// grant left on the former owner, so list every write privilege
			// after-create.sql grants and check who holds each one. SELECT
			// is left out: postgis_topology grants it to PUBLIC itself.
			Name:           "only the new owner holds the postgis_topology write grants after-create.sql gave pg_database_owner",
			StandardOnly:   true,
			Cmd:            "psql -U postgres -d testdb -t -A -c \"" + topologyWriteGrantsQuery + "\"",
			ExpectedOutput: expectTrimmed("new_owner_role:topology.layer:DELETE,new_owner_role:topology.layer:INSERT,new_owner_role:topology.layer:UPDATE,new_owner_role:topology.topology:DELETE,new_owner_role:topology.topology:INSERT,new_owner_role:topology.topology:UPDATE,new_owner_role:topology.topology_id_seq:USAGE"),
		},
	}
}

// topologyWriteGrantsQuery lists role:object:privilege for every write
// privilege postgis_topology's after-create.sql grants, held by either the
// new or the former owner of testdb.
const topologyWriteGrantsQuery = `SELECT string_agg(r || ':' || o || ':' || p, ',' ORDER BY r, o, p) FROM unnest(ARRAY['new_owner_role', 'gate_test_role']) AS rr(r) CROSS JOIN LATERAL (SELECT o, p FROM unnest(ARRAY['topology.topology', 'topology.layer']) o, unnest(ARRAY['INSERT', 'UPDATE', 'DELETE']) p WHERE has_table_privilege(r, o, p) UNION ALL SELECT 'topology.topology_id_seq', 'USAGE' WHERE has_sequence_privilege(r, 'topology.topology_id_seq', 'USAGE')) g`
