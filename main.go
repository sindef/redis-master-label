package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/go-redis/redis/v8"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// version is stamped at build time with -ldflags "-X main.version=<release
// tag>"; the release workflow passes the tag to the Docker build through
// --build-arg VERSION. Unstamped (local or CI test) builds report "dev".
var version = "dev"

var (
	redisAddr          = flag.String("redis-addr", "localhost:6379", "Redis server address")
	redisPassword      = flag.String("redis-password", "", "Redis password")
	redisTLS           = flag.Bool("redis-tls", false, "Enable TLS for Redis connection")
	redisTLSSkipVerify = flag.Bool("redis-tls-skip-verify", false, "Skip TLS certificate verification for Redis connection")
	labelKey           = flag.String("label-key", "redis-role", "Kubernetes label key to set")
	labelValue         = flag.String("label-value", "master", "Kubernetes label value for master")
	podName            = flag.String("pod-name", "", "Pod name to label (defaults to HOSTNAME env var)")
	podNamespace       = flag.String("pod-namespace", "", "Pod namespace (defaults to POD_NAMESPACE env var)")
	checkInterval      = flag.Duration("check-interval", 10*time.Second, "Interval to check Redis role")
	healthPort         = flag.String("health-port", "8080", "Port for health check HTTP server")
	showVersion        = flag.Bool("version", false, "Print the build version and exit")
)

var (
	healthStatus struct {
		mu                  sync.RWMutex
		consecutiveFailures int
		isHealthy           bool
	}
)

func main() {
	flag.Parse()

	if *showVersion {
		fmt.Printf("redis-master-label %s\n", version)
		return
	}

	if err := validateCheckInterval(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	if *podName == "" {
		*podName = os.Getenv("HOSTNAME")
		if *podName == "" {
			fmt.Fprintf(os.Stderr, "pod-name must be set or HOSTNAME env var must be available\n")
			os.Exit(1)
		}
	}

	if *podNamespace == "" {
		*podNamespace = os.Getenv("POD_NAMESPACE")
		if *podNamespace == "" {
			*podNamespace = "default"
		}
	}

	config, err := rest.InClusterConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to get in-cluster config: %v\n", err)
		os.Exit(1)
	}

	config = boundRestConfig(config)
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create Kubernetes client: %v\n", err)
		os.Exit(1)
	}

	redisOptions, err := redisOptionsFromFlags()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}

	rdb := redis.NewClient(redisOptions)
	defer rdb.Close()

	ctx := context.Background()

	// Bind the health check HTTP server before entering the main loop so a
	// bind failure (port taken, invalid --health-port) aborts startup instead
	// of silently running without /healthz.
	errCh, err := startHealthServer(*healthPort)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to bind health check server on port %s: %v\n", *healthPort, err)
		os.Exit(1)
	}

	// Initialize health status as healthy
	healthStatus.mu.Lock()
	healthStatus.isHealthy = true
	healthStatus.consecutiveFailures = 0
	healthStatus.mu.Unlock()

	for {
		// Surface an unexpected health server death without blocking the loop.
		select {
		case err := <-errCh:
			if err != nil && err != http.ErrServerClosed {
				fmt.Fprintf(os.Stderr, "health check server error: %v\n", err)
				os.Exit(1)
			}
		default:
		}

		if err := runPollIteration(ctx, rdb, clientset); err != nil {
			fmt.Fprintf(os.Stderr, "error checking Redis role: %v\n", err)
		}
		time.Sleep(*checkInterval)
	}
}

// validateRedisTLSFlags rejects a nonsensical TLS flag combination:
// --redis-tls-skip-verify without --redis-tls. Without TLS the connection is
// plaintext, so the requested certificate-skip never applies and would leave
// the operator believing a setting is in force that does nothing.
func validateRedisTLSFlags() error {
	if *redisTLSSkipVerify && !*redisTLS {
		return fmt.Errorf("--redis-tls-skip-verify requires --redis-tls: without --redis-tls the connection is plaintext and the flag has no effect")
	}
	return nil
}

// redisOptionsFromFlags builds the redis.Options for the client from the
// --redis-* flags (and the REDIS_PASSWORD environment fallback). It is the
// single place a TLS config is attached: a TLS config with
// InsecureSkipVerify matching --redis-tls-skip-verify only when --redis-tls
// is set, never otherwise (README "Configuration"):
//
//	--redis-tls=false: TLSConfig stays nil even with
//	                   --redis-tls-skip-verify set, because the connection is
//	                   plaintext.
//	--redis-tls=true:  TLSConfig carries InsecureSkipVerify from
//	                   --redis-tls-skip-verify.
//
// Startup config invalid in combination (--redis-tls-skip-verify without
// --redis-tls) is rejected instead of applied silently.
func redisOptionsFromFlags() (*redis.Options, error) {
	if err := validateRedisTLSFlags(); err != nil {
		return nil, err
	}

	options := &redis.Options{
		Addr:         *redisAddr,
		Password:     resolveRedisPassword(),
		DialTimeout:  backendTimeout(),
		ReadTimeout:  backendTimeout(),
		WriteTimeout: backendTimeout(),
	}

	if *redisTLS {
		options.TLSConfig = &tls.Config{
			InsecureSkipVerify: *redisTLSSkipVerify,
		}
	}

	return options, nil
}

// validateCheckInterval rejects a non-positive --check-interval. time.Sleep
// returns immediately for such values, so the poll loop would busy-spin,
// hammering the Redis server and the Kubernetes API server.
func validateCheckInterval() error {
	if *checkInterval <= 0 {
		return fmt.Errorf("--check-interval must be positive, got %v", *checkInterval)
	}
	return nil
}

// resolveRedisPassword returns the credential for the Redis connection. The
// explicit --redis-password flag wins; when it is empty, the REDIS_PASSWORD
// environment variable is used. Environment is the preferred way to supply
// the credential in Kubernetes (valueFrom.secretKeyRef on the env var):
// a password passed on the command line lands in the pod spec and in
// /proc/<pid>/cmdline, both readable by anyone who can inspect the pod.
func resolveRedisPassword() string {
	if *redisPassword != "" {
		return *redisPassword
	}
	return os.Getenv("REDIS_PASSWORD")
}

// roleQuerier answers context-bound Redis commands (ROLE) without requiring a
// live connection, so the ROLE handling stays testable with a narrow stub.
type roleQuerier interface {
	Do(ctx context.Context, args ...interface{}) *redis.Cmd
}

// checkAndLabel reads the Redis ROLE reply and applies or removes the label.
func checkAndLabel(ctx context.Context, rdb roleQuerier, clientset kubernetes.Interface) error {
	role, err := queryRole(ctx, rdb)
	if err != nil {
		return fmt.Errorf("failed to execute ROLE command: %w", err)
	}

	roleStr, err := roleFromResponse(role)
	if err != nil {
		return err
	}

	return applyLabel(ctx, clientset, roleStr)
}

func roleFromResponse(role interface{}) (string, error) {
	roleArray, ok := role.([]interface{})
	if !ok || len(roleArray) == 0 {
		return "", fmt.Errorf("unexpected ROLE response format")
	}

	roleStr, ok := roleArray[0].(string)
	if !ok {
		return "", fmt.Errorf("unexpected ROLE response format")
	}
	return roleStr, nil
}

// labelUpdateAttempts bounds how many Get+Update pairs one label write may
// issue. Update is resourceVersion-checked, so a conflict means another actor
// (kubectl, an operator, a sidecar, a mutating controller, another replica of
// this labeler) wrote the pod between the read and the write. A couple of
// retries converge on the object as it is now instead of leaving the pod
// unlabeled until the next --check-interval; more would just spin under
// sustained contention.
const labelUpdateAttempts = 3

// updatePodLabel writes or removes the label with a Get+Update pair and retries
// the pair when the API server answers with a conflict. Each attempt re-reads
// the pod, so the object sent back is current and carries both the label this
// call sets and every change the competing writer made: Update replaces the
// whole object, and a stale copy would undo the other writer's work.
// value nil removes the key.
func updatePodLabel(ctx context.Context, clientset kubernetes.Interface, value *string) error {
	var lastErr error
	for attempt := 0; attempt < labelUpdateAttempts; attempt++ {
		pod, err := clientset.CoreV1().Pods(*podNamespace).Get(ctx, *podName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get pod: %w", err)
		}
		if value == nil {
			delete(pod.Labels, *labelKey)
		} else {
			if pod.Labels == nil {
				pod.Labels = map[string]string{}
			}
			pod.Labels[*labelKey] = *value
		}
		_, lastErr = clientset.CoreV1().Pods(*podNamespace).Update(ctx, pod, metav1.UpdateOptions{})
		if lastErr == nil {
			return nil
		}
		if !apierrors.IsConflict(lastErr) {
			return lastErr
		}
	}
	return lastErr
}

func applyLabel(ctx context.Context, clientset kubernetes.Interface, roleStr string) error {
	// The read only decides whether a write is needed; the write re-reads the
	// pod and retries on conflict, so a writer running in between cannot make
	// the label fail.
	pod, err := clientset.CoreV1().Pods(*podNamespace).Get(ctx, *podName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("failed to get pod: %w", err)
	}

	currentValue, exists := pod.Labels[*labelKey]

	if roleStr == "master" {
		// Label the pod if it's master
		if !exists || currentValue != *labelValue {
			value := *labelValue
			if err := updatePodLabel(ctx, clientset, &value); err != nil {
				return fmt.Errorf("failed to update pod label: %w", err)
			}
			fmt.Printf("Labeled pod %s/%s with %s=%s\n", *podNamespace, *podName, *labelKey, *labelValue)
		}
	} else {
		// Remove the label whenever the pod is no longer master and the key is
		// present, whatever value it currently holds. A value-scoped check would
		// leave a foreign or stale value under the key, so a Service selecting
		// on that key would keep routing to a pod that is no longer master.
		if exists {
			if err := updatePodLabel(ctx, clientset, nil); err != nil {
				return fmt.Errorf("failed to remove pod label: %w", err)
			}
			fmt.Printf("Removed label %s from pod %s/%s (no longer master)\n", *labelKey, *podNamespace, *podName)
		}
	}

	return nil
}

func healthHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		healthStatus.mu.RLock()
		healthy := healthStatus.isHealthy
		healthStatus.mu.RUnlock()

		if healthy {
			w.WriteHeader(http.StatusOK)
			fmt.Fprintf(w, "OK\n")
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintf(w, "Unhealthy\n")
		}
	})
	return mux
}

// startHealthServer owns the bind: it returns the net.Listener (owned by the
// caller so Serve errors stay visible) plus a buffered channel reporting a
// fatal Serve error. A bind failure returns an error before main's loop runs.
func startHealthServer(port string) (<-chan error, error) {
	listener, err := net.Listen("tcp", ":"+port)
	if err != nil {
		return nil, fmt.Errorf("failed to bind health check server on port %s: %v", port, err)
	}

	fmt.Printf("Starting health check server on port %s\n", port)
	return serveHealth(listener), nil
}

// serveHealth runs the health server on an already-bound listener and reports
// a fatal Serve error (http.ErrServerClosed excluded) on a buffered channel.
func serveHealth(listener net.Listener) <-chan error {
	errCh := make(chan error, 1)
	server := &http.Server{
		Handler: healthHandler(),
	}

	go func() {
		if serveErr := server.Serve(listener); serveErr != nil && serveErr != http.ErrServerClosed {
			errCh <- serveErr
		}
	}()

	return errCh
}

// backendTimeout is the per-call budget for backend work. Half the check
// interval keeps each bounded call inside one iteration and leaves room for
// the sleep between iterations; 100ms is the floor for tiny intervals so a
// healthy local Redis is not misreported.
func backendTimeout() time.Duration {
	timeout := *checkInterval / 2
	if timeout < 100*time.Millisecond {
		timeout = 100 * time.Millisecond
	}
	return timeout
}

// runPollIteration performs one poll iteration under its own deadline, so a
// stalled Redis or Kubernetes API call turns /healthz into 503 instead of
// freezing the loop at a stale 200. Half the check interval leaves room for the
// sleep between iterations. The returned error is the label-phase error; health
// was already updated inside the same deadline.
func runPollIteration(ctx context.Context, rdb roleQuerier, clientset kubernetes.Interface) error {
	iterCtx, cancel := context.WithTimeout(ctx, backendTimeout())
	defer cancel()

	updateHealthStatus(iterCtx, rdb)

	err := checkAndLabel(iterCtx, rdb, clientset)
	if err != nil && isTimeoutError(err) {
		// A label-phase timeout is recorded directly. Probing ROLE again could
		// succeed a moment after the deadline and reset health to healthy while
		// the backend is still stalled.
		recordHealthTimeout()
	}
	return err
}

// boundRestConfig sets a request timeout on the in-cluster client config.
// rest.InClusterConfig leaves Timeout unset (no limit), so a half-open API
// connection would otherwise block the poll loop forever.
func boundRestConfig(config *rest.Config) *rest.Config {
	config.Timeout = backendTimeout()
	return config
}

// isTimeoutError reports whether err came from the iteration deadline or from
// the Kubernetes client's own request timeout. Both mean the backend stalled,
// rather than answering with a role.
func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// queryRole runs ROLE under ctx and races it against the deadline, so even a
// client that ignores cancellation cannot block the health path.
func queryRole(ctx context.Context, rdb roleQuerier) (interface{}, error) {
	type roleResult struct {
		role interface{}
		err  error
	}

	done := make(chan roleResult, 1)
	go func() {
		role, err := rdb.Do(ctx, "ROLE").Result()
		done <- roleResult{role: role, err: err}
	}()

	select {
	case res := <-done:
		return res.role, res.err
	case <-ctx.Done():
		// Prefer a reply that already arrived over the expired deadline.
		select {
		case res := <-done:
			return res.role, res.err
		default:
			return nil, ctx.Err()
		}
	}
}

func recordHealthFailure() {
	healthStatus.mu.Lock()
	healthStatus.consecutiveFailures++
	if healthStatus.consecutiveFailures >= 3 {
		healthStatus.isHealthy = false
	}
	healthStatus.mu.Unlock()
}

// recordHealthTimeout marks the labeler unhealthy on the first stalled
// backend call: the deadline already proves the backend did not answer.
func recordHealthTimeout() {
	healthStatus.mu.Lock()
	healthStatus.consecutiveFailures++
	healthStatus.isHealthy = false
	healthStatus.mu.Unlock()
}

func recordHealthSuccess() {
	healthStatus.mu.Lock()
	healthStatus.consecutiveFailures = 0
	healthStatus.isHealthy = true
	healthStatus.mu.Unlock()
}

func updateHealthStatus(ctx context.Context, rdb roleQuerier) {
	_, err := queryRole(ctx, rdb)
	if err != nil {
		if isTimeoutError(err) {
			recordHealthTimeout()
			return
		}
		recordHealthFailure()
		return
	}

	recordHealthSuccess()
}
