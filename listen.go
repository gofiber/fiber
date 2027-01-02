// ⚡️ Fiber is an Express inspired web framework written in Go with ☕️
// 🤖 GitHub Repository: https://github.com/gofiber/fiber
// 📌 API Documentation: https://docs.gofiber.io

package fiber

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/gofiber/utils/v2"
	"github.com/mattn/go-colorable"
	"github.com/mattn/go-isatty"
	"golang.org/x/crypto/acme/autocert"

	"github.com/gofiber/fiber/v3/internal/hostname"
	"github.com/gofiber/fiber/v3/log"
)

// Figlet text to show Fiber ASCII art on startup message
var figletFiberText = `
    _______ __
   / ____(_) /_  ___  _____
  / /_  / / __ \/ _ \/ ___/
 / __/ / / /_/ /  __/ /
/_/   /_/_.___/\___/_/          %s`

const (
	globalIpv4Addr = "0.0.0.0"

	// alpnHTTP11 is the ALPN protocol ID of HTTP/1.1 (RFC 7301 Section 6), the protocol the server speaks.
	alpnHTTP11 = "http/1.1"
)

// ErrCertFileAndKeyRequired indicates that only one of CertFile and CertKeyFile was set.
var ErrCertFileAndKeyRequired = errors.New("tls: CertFile and CertKeyFile must both be set to serve TLS")

// ListenConfig is a struct to customize startup of Fiber.
type ListenConfig struct {
	// GracefulContext is a field to shutdown Fiber by given context gracefully.
	//
	// A context that is done before the server starts to serve, including one that is
	// already done when Listen or Listener is called, shuts it down the same way:
	// Listen and Listener return once the shutdown has finished.
	//
	// With EnablePrefork, the context of the master stops the children too, and Listen
	// returns in the master once they are gone. ShutdownTimeout applies to all of them
	// together. The context of a child stops only that child, which the master then
	// replaces.
	//
	// Default: nil
	GracefulContext context.Context `json:"graceful_context"` //nolint:containedctx // It's needed to set context inside Listen.

	// PreforkLogger sets a custom logger for the prefork process manager.
	// This only applies when EnablePrefork is true.
	//
	// Default: Fiber's built-in logger (log.Infof)
	PreforkLogger PreforkLogger `json:"prefork_logger"`

	// TLSConfigFunc allows customizing tls.Config as you want.
	//
	// Ignored when TLSConfig is set: configure that tls.Config directly instead.
	//
	// Default: nil
	TLSConfigFunc func(tlsConfig *tls.Config) `json:"tls_config_func"`

	// TLSConfig is cloned and served as supplied, enabling external certificate
	// providers via GetCertificate. It replaces the other TLS settings rather than
	// seeding them, so there is no mutual TLS unless its ClientAuth requires it.
	//
	// Default: nil
	TLSConfig *tls.Config `json:"tls_config"`

	// ListenerAddrFunc is called with the net.Addr of the listener that Listen creates,
	// for example to read the port the OS picked for ":0". It cannot change the listener.
	// With prefork it runs once in each child process, and Listener does not call it.
	//
	// Default: nil
	ListenerAddrFunc func(addr net.Addr) `json:"listener_addr_func"`

	// BeforeServeFunc allows customizing and accessing fiber app before serving the app.
	//
	// Default: nil
	BeforeServeFunc func(app *App) error `json:"before_serve_func"`

	// AutoCertManager manages TLS certificates automatically using the ACME protocol,
	// Enables integration with Let's Encrypt or other ACME-compatible providers.
	//
	// Default: nil
	AutoCertManager *autocert.Manager `json:"auto_cert_manager"`

	// Known networks are "tcp", "tcp4" (IPv4-only), "tcp6" (IPv6-only), "unix" (Unix Domain Sockets)
	// WARNING: When prefork is set to true, only "tcp4" and "tcp6" can be chosen. Listen returns an error for "unix".
	//
	// Default: NetworkTCP4
	ListenerNetwork string `json:"listener_network"`

	// CertFile is a path of certificate file.
	// If you want to use TLS, you have to enter this field.
	//
	// Default : ""
	CertFile string `json:"cert_file"`

	// KeyFile is a path of certificate's private key.
	// If you want to use TLS, you have to enter this field.
	//
	// Default : ""
	CertKeyFile string `json:"cert_key_file"`

	// CertClientFile is a path of the CA bundle used to verify client
	// certificates, which is how ListenConfig asks for mTLS. Ignored when
	// TLSConfig is set: its ClientAuth decides instead, against its ClientCAs.
	//
	// Default : ""
	CertClientFile string `json:"cert_client_file"`

	// When the graceful shutdown begins, use this field to set the timeout
	// duration. If the timeout is reached, OnPostShutdown will be called with the error.
	// It bounds the wait for connections only; Listen also waits for the shutdown hooks.
	// ShutdownDelay does not count toward it.
	// Negative disables the timeout and waits indefinitely; zero applies the default.
	//
	// Default: 10 * time.Second
	ShutdownTimeout time.Duration `json:"shutdown_timeout"`

	// ShutdownDelay is how long the server keeps serving after a shutdown begins, before its
	// listener closes. If the readiness check fails while App.IsShuttingDown is true, the delay
	// gives a load balancer time to notice and stop sending requests. Requests that still arrive
	// are answered as usual, with "Connection: close".
	//
	// Shutdown, ShutdownWithTimeout and the shutdown of a GracefulContext all wait for it. The
	// context of ShutdownWithContext covers it too. There is no delay if the server is not serving
	// yet when the shutdown begins. With EnablePrefork, each child waits for its own delay.
	//
	// Default: 0 (no delay)
	ShutdownDelay time.Duration `json:"shutdown_delay"`

	// PreforkRecoverInterval delays the respawn of a crashed child process by this
	// duration, and by at least 100 milliseconds: if a signal has stopped the child,
	// it may be about to stop the master too. This only applies when EnablePrefork is
	// true.
	//
	// Default: 0 (respawn after 100 milliseconds)
	PreforkRecoverInterval time.Duration `json:"prefork_recover_interval"`

	// PreforkShutdownGracePeriod is how long the child processes have to exit once
	// the shutdown of the prefork master has reached its time limit. The master kills
	// the ones that take longer. A child whose app does not react to the shutdown has
	// as long after it, and then exits on its own. This only applies when
	// EnablePrefork is true.
	//
	// Default: 5 * time.Second
	PreforkShutdownGracePeriod time.Duration `json:"prefork_shutdown_grace_period"`

	// PreforkRecoverThreshold defines the maximum number of times a child process
	// can be restarted after crashing before the master process exits with an error.
	// This only applies when EnablePrefork is true.
	//
	// Default: max(1, runtime.GOMAXPROCS(0) / 2)
	PreforkRecoverThreshold int `json:"prefork_recover_threshold"`

	// MaxConcurrentStreams is how many requests a client can run at once on one HTTP/2
	// connection. Each of them takes a handler and up to BodyLimit of memory, and Concurrency
	// counts connections only. A client that wants to run more waits or opens another connection.
	//
	// Default: DefaultMaxConcurrentStreams
	MaxConcurrentStreams int `json:"max_concurrent_streams"`

	// FileMode to set for Unix Domain Socket (ListenerNetwork must be "unix").
	// It has no effect on a Linux abstract socket, an address that starts with "@", which has no file.
	//
	// Default: 0770
	UnixSocketFileMode os.FileMode `json:"unix_socket_file_mode"`

	// TLSMinVersion sets the minimum TLS version: tls.VersionTLS12 or
	// tls.VersionTLS13. Listen panics for any other value. Fiber checks only
	// this field: a MinVersion set in TLSConfigFunc or TLSConfig reaches
	// crypto/tls unchanged, even TLS 1.0 or 1.1.
	//
	// Ignored when TLSConfig is set: set MinVersion on that tls.Config instead.
	//
	// Default: tls.VersionTLS12
	TLSMinVersion uint16 `json:"tls_min_version"`

	// When set to true, it will not print out the «Fiber» ASCII art and listening address.
	//
	// Default: false
	DisableStartupMessage bool `json:"disable_startup_message"`

	// HTTP2 serves HTTP/2 as well, to clients that ask for it over TLS. net/http's server reads
	// their requests, and the handlers answer them as usual. HTTP/1.1, which WebSockets use, stays
	// on fasthttp. c.Hijack does not work over HTTP/2. Without TLS, HTTP2 has no effect.
	//
	// A listener passed to Listener has to offer HTTP/2 itself, with "h2" in the NextProtos of its
	// tls.Config.
	//
	// Default: false
	HTTP2 bool `json:"http2"`

	// When set to true, this will spawn multiple Go processes listening on the same port.
	//
	// Default: false
	EnablePrefork bool `json:"enable_prefork"`

	// If set to true, will print all routes with their method, path and handler.
	//
	// Default: false
	EnablePrintRoutes bool `json:"enable_print_routes"`
}

// listenConfigDefault is a function to set default values of ListenConfig.
func listenConfigDefault(config ...ListenConfig) ListenConfig {
	if len(config) < 1 {
		return ListenConfig{
			TLSMinVersion:        tls.VersionTLS12,
			ListenerNetwork:      NetworkTCP4,
			UnixSocketFileMode:   0o770,
			ShutdownTimeout:      10 * time.Second,
			MaxConcurrentStreams: DefaultMaxConcurrentStreams,
		}
	}

	cfg := config[0]
	if cfg.ListenerNetwork == "" {
		cfg.ListenerNetwork = NetworkTCP4
	}

	if cfg.UnixSocketFileMode == 0 {
		cfg.UnixSocketFileMode = 0o770
	}

	if cfg.TLSMinVersion == 0 {
		cfg.TLSMinVersion = tls.VersionTLS12
	}

	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = 10 * time.Second
	}

	if cfg.MaxConcurrentStreams <= 0 {
		cfg.MaxConcurrentStreams = DefaultMaxConcurrentStreams
	}

	return cfg
}

// validateTLSMinVersion rejects a version this package will not build a
// tls.Config from. Asked only where the field is read: rejecting it in the
// defaults panicked before warnSupersededTLSFields or
// warnIgnoredTLSFieldsOnListener could say the value was being ignored anyway,
// which is the diagnostic a stale TLS 1.1 most needs.
func validateTLSMinVersion(cfg *ListenConfig) {
	if cfg.TLSMinVersion != tls.VersionTLS12 && cfg.TLSMinVersion != tls.VersionTLS13 {
		panic("unsupported TLS version, please use tls.VersionTLS12 or tls.VersionTLS13")
	}
}

// Listen serves HTTP requests from the given addr.
// You should enter custom ListenConfig to customize startup. (TLS, mTLS, prefork...)
//
//	app.Listen(":8080")
//	app.Listen("127.0.0.1:8080")
//	app.Listen(":8080", ListenConfig{EnablePrefork: true})
func (app *App) Listen(addr string, config ...ListenConfig) error {
	cfg := listenConfigDefault(config...)

	// Configure TLS
	var tlsConfig *tls.Config
	var tlsHandler *TLSHandler
	if cfg.TLSConfig != nil {
		tlsConfig = cfg.TLSConfig.Clone()
		warnSupersededTLSFields(&cfg)
	} else {
		validateTLSMinVersion(&cfg)

		switch {
		case cfg.AutoCertManager != nil && (cfg.CertFile != "" || cfg.CertKeyFile != ""):
			return ErrAutoCertWithCertFile
		case cfg.CertFile != "" && cfg.CertKeyFile != "":
			cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.CertKeyFile)
			if err != nil {
				return fmt.Errorf("tls: cannot load TLS key pair from certFile=%q and keyFile=%q: %w", cfg.CertFile, cfg.CertKeyFile, err)
			}

			tlsHandler = &TLSHandler{}
			tlsConfig = &tls.Config{
				MinVersion: cfg.TLSMinVersion,
				Certificates: []tls.Certificate{
					cert,
				},
				GetCertificate: tlsHandler.GetClientInfo,
				// The one protocol the server speaks. Named, it is selected for a client that offers it, and a client
				// that offers only others is refused with no_application_protocol (RFC 7301 Section 3.2) instead of
				// having its bytes read as HTTP, which is how one protocol is turned against another on a shared
				// certificate (RFC 9325 Section 3.8). A client that sends no ALPN extension is served as before.
				NextProtos: []string{alpnHTTP11},
			}

		case cfg.CertFile != "" || cfg.CertKeyFile != "":
			// Half a key pair is a misconfiguration: refuse rather than serve plaintext.
			return ErrCertFileAndKeyRequired

		case cfg.AutoCertManager != nil:
			tlsConfig = &tls.Config{
				MinVersion:     cfg.TLSMinVersion,
				GetCertificate: cfg.AutoCertManager.GetCertificate,
				NextProtos:     []string{alpnHTTP11, "acme-tls/1"},
			}
		default:
		}

		if tlsConfig != nil {
			if err := applyClientCert(tlsConfig, cfg.CertClientFile); err != nil {
				return err
			}

			if tlsHandler != nil {
				// Attach the tlsHandler to the config
				app.SetTLSHandler(tlsHandler)
			}
		}

		if tlsConfig != nil && cfg.TLSConfigFunc != nil {
			cfg.TLSConfigFunc(tlsConfig)
		}
	}

	switch {
	case !cfg.HTTP2:
		// An app can serve HTTP/2 itself: its call of NextProto names the protocol in the server's TLSConfig.
		if offersHTTP2(tlsConfig) && !offersHTTP2(app.server.TLSConfig) {
			log.Warn(`[Listen] the TLS config offers "h2", but HTTP2 is not set: a client that selects it gets no answer.`)
		}
	case tlsConfig == nil:
		log.Warn("[Listen] HTTP2 is ignored: it needs TLS.")
	case !hasHTTP2Cipher(tlsConfig):
		log.Warn("[Listen] HTTP2 is ignored: with TLS 1.2, it needs TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256 or " +
			"TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256 in CipherSuites.")
		withdrawHTTP2(tlsConfig)
	default:
		offerHTTP2(tlsConfig)
	}

	// Start prefork
	if cfg.EnablePrefork {
		return app.prefork(addr, tlsConfig, &cfg)
	}

	// The defaults fill in UnixSocketFileMode, so only the caller's own config tells whether it was set
	if len(config) > 0 && config[0].UnixSocketFileMode != 0 && cfg.ListenerNetwork == NetworkUnix && isAbstractSocket(addr) {
		log.Warnf("[Listen] UnixSocketFileMode is ignored: the abstract socket %q has no file, so any local "+
			"process in the same network namespace can connect to it.", addr)
	}

	// Configure Listener
	ln, err := app.createListener(addr, tlsConfig, &cfg)
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}

	// Start the run only once the listener exists, so that a bind that fails never runs the
	// shutdown hooks, even for a GracefulContext that is already done, nor takes the shutdown
	// that an earlier Shutdown left for the next run.
	run := app.startRun(&cfg)
	defer run.stopAndWait()

	// Close the listener on any path that doesn't reach Serve (which otherwise
	// takes ownership of it) — an early error return or a panicking hook — so
	// the bound socket isn't leaked.
	served := false
	defer func() {
		if !served {
			_ = ln.Close() //nolint:errcheck // best-effort cleanup on the error path
		}
	}()

	// prepare the server for the start
	app.startupProcess()

	listenData := app.prepareListenData(ln.Addr().String(), getTLSConfig(ln) != nil, &cfg, nil)

	// run hooks
	app.runOnListenHooks(listenData)

	// Print startup message & routes
	app.printMessages(&cfg, listenData)

	// Serve
	if cfg.BeforeServeFunc != nil {
		if err := cfg.BeforeServeFunc(app); err != nil {
			return err
		}
	}
	app.hookServer()

	served = true
	return app.serve(run, ln)
}

// warnSupersededTLSFields logs the ListenConfig TLS fields a supplied TLSConfig
// supersedes. CertClientFile is where silence is dangerous: it is the only way
// ListenConfig asks for mTLS, and a TLSConfig says nothing about it by default.
func warnSupersededTLSFields(cfg *ListenConfig) {
	if cfg.CertClientFile != "" {
		log.Warn("[Listen] TLSConfig supersedes CertClientFile: a client certificate is required only if " +
			"TLSConfig sets ClientAuth to a Require mode, with ClientCAs as the roots it verifies against.")
	}

	var ignored []string
	if cfg.CertFile != "" || cfg.CertKeyFile != "" {
		ignored = append(ignored, "CertFile/CertKeyFile")
	}
	// Zero is unset and listenConfigDefault fills in TLS 1.2, so only a caller who
	// asked for something else is losing anything here.
	if cfg.TLSMinVersion != 0 && cfg.TLSMinVersion != tls.VersionTLS12 {
		ignored = append(ignored, "TLSMinVersion")
	}
	if cfg.AutoCertManager != nil {
		ignored = append(ignored, "AutoCertManager")
	}
	if cfg.TLSConfigFunc != nil {
		ignored = append(ignored, "TLSConfigFunc")
	}
	if len(ignored) > 0 {
		log.Warnf("[Listen] TLSConfig supersedes %s.", strings.Join(ignored, ", "))
	}
}

// warnIgnoredTLSFieldsOnListener reports TLS settings App.Listener cannot honor.
// It serves the listener it is handed, so CertClientFile buys no client-
// certificate verification — and unless the caller wrapped it, no TLS either.
func warnIgnoredTLSFieldsOnListener(cfg *ListenConfig, ln net.Listener) {
	if cfg.CertClientFile != "" {
		log.Warn("[Listener] CertClientFile is ignored: a client certificate is required only if the supplied " +
			"listener already asks for one. Wrap it with tls.NewListener using a tls.Config whose ClientAuth " +
			"is a Require mode.")
	}

	var ignored []string
	if cfg.TLSConfig != nil {
		ignored = append(ignored, "TLSConfig")
	}
	if cfg.CertFile != "" || cfg.CertKeyFile != "" {
		ignored = append(ignored, "CertFile/CertKeyFile")
	}
	if cfg.TLSMinVersion != 0 && cfg.TLSMinVersion != tls.VersionTLS12 {
		ignored = append(ignored, "TLSMinVersion")
	}
	if cfg.AutoCertManager != nil {
		ignored = append(ignored, "AutoCertManager")
	}
	if cfg.TLSConfigFunc != nil {
		ignored = append(ignored, "TLSConfigFunc")
	}
	tlsConfig := getTLSConfig(ln)
	if cfg.HTTP2 && !offersHTTP2(tlsConfig) {
		ignored = append(ignored, `HTTP2 (there is no "h2" in its NextProtos)`)
	}
	if len(ignored) == 0 {
		return
	}

	suffix := "."
	if tlsConfig == nil {
		suffix = "; this listener is not serving TLS."
	}
	log.Warnf("[Listener] serves the supplied listener as-is, so %s %s ignored%s",
		strings.Join(ignored, ", "), pluralIsAre(len(ignored)), suffix)
}

func pluralIsAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

func applyClientCert(tlsConfig *tls.Config, certClientFile string) error {
	if certClientFile == "" {
		return nil
	}

	clientCACert, err := os.ReadFile(filepath.Clean(certClientFile))
	if err != nil {
		return fmt.Errorf("failed to read client CA file %q: %w", certClientFile, err)
	}

	clientCertPool := x509.NewCertPool()
	if ok := clientCertPool.AppendCertsFromPEM(clientCACert); !ok {
		return fmt.Errorf("failed to parse client CA certificate from %q", certClientFile)
	}

	tlsConfig.ClientAuth = tls.RequireAndVerifyClientCert
	tlsConfig.ClientCAs = clientCertPool

	return nil
}

// Listener serves HTTP requests from the given listener.
// You should enter custom ListenConfig to customize startup. (prefork, startup message, graceful shutdown...)
//
// The listener is served exactly as supplied, so every TLS field of the config
// is ignored — including CertClientFile. Wrap it with tls.NewListener yourself
// to serve TLS or require a client certificate.
func (app *App) Listener(ln net.Listener, config ...ListenConfig) error {
	cfg := listenConfigDefault(config...)
	warnIgnoredTLSFieldsOnListener(&cfg, ln)

	// The startup message depends on the network, and only the listener tells which one it uses
	cfg.ListenerNetwork = ln.Addr().Network()

	// Graceful shutdown
	run := app.startRun(&cfg)
	defer run.stopAndWait()

	// prepare the server for the start
	app.startupProcess()

	// Prefork is not supported for custom listeners
	if cfg.EnablePrefork {
		log.Warn("Prefork isn't supported for custom listeners.")
		cfg.EnablePrefork = false
	}

	listenData := app.prepareListenData(ln.Addr().String(), getTLSConfig(ln) != nil, &cfg, nil)

	// run hooks
	app.runOnListenHooks(listenData)

	// Print startup message & routes
	app.printMessages(&cfg, listenData)

	// Serve
	if cfg.BeforeServeFunc != nil {
		if err := cfg.BeforeServeFunc(app); err != nil {
			return err
		}
	}

	app.hookServer()

	return app.serve(run, ln)
}

// listenUnix listens on a unix socket whose file never has more permissions than mode where the system can set the
// mode before the bind, see setUnboundSocketMode. The umask still applies, and elsewhere it alone decides the mode,
// so the caller has to set the mode on the file as well.
func listenUnix(addr string, tlsConfig *tls.Config, mode os.FileMode) (net.Listener, error) {
	if tlsConfig != nil && len(tlsConfig.Certificates) == 0 &&
		tlsConfig.GetCertificate == nil && tlsConfig.GetConfigForClient == nil {
		// tls.NewListener accepts a config without certificates, tls.Listen returns the error for it
		return tls.Listen(NetworkUnix, addr, tlsConfig) //nolint:wrapcheck // createListener wraps it
	}

	lc := net.ListenConfig{
		Control: func(_, _ string, conn syscall.RawConn) error {
			return conn.Control(func(fd uintptr) { setUnboundSocketMode(fd, mode) })
		},
	}
	ln, err := lc.Listen(context.Background(), NetworkUnix, addr)
	if err != nil {
		return nil, err //nolint:wrapcheck // createListener wraps it
	}
	if tlsConfig != nil {
		ln = tls.NewListener(ln, tlsConfig)
	}
	return ln, nil
}

// Create listener function.
func (*App) createListener(addr string, tlsConfig *tls.Config, cfg *ListenConfig) (net.Listener, error) {
	if cfg == nil {
		cfg = &ListenConfig{}
	}
	var listener net.Listener
	var err error

	// An abstract socket has no file to remove or to set a mode on
	hasSocketFile := cfg.ListenerNetwork == NetworkUnix && !isAbstractSocket(addr)

	// Remove previously created socket, to make sure it's possible to listen
	if hasSocketFile {
		if err = os.Remove(addr); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("unexpected error when trying to remove unix socket file %q: %w", addr, err)
		}
	}

	switch {
	case cfg.ListenerNetwork == NetworkUnix:
		listener, err = listenUnix(addr, tlsConfig, cfg.UnixSocketFileMode)
	case tlsConfig != nil:
		listener, err = tls.Listen(cfg.ListenerNetwork, addr, tlsConfig)
	default:
		listener, err = net.Listen(cfg.ListenerNetwork, addr)
	}

	// Check for error before using the listener
	if err != nil {
		// Wrap the error from tls.Listen/net.Listen
		return nil, fmt.Errorf("failed to listen: %w", err)
	}

	// Close the listener unless it is returned: on an error, or when ListenerAddrFunc panics.
	returned := false
	defer func() {
		if !returned {
			_ = listener.Close() //nolint:errcheck // best-effort cleanup on the error path
		}
	}()

	if hasSocketFile {
		if err = os.Chmod(addr, cfg.UnixSocketFileMode); err != nil {
			return nil, fmt.Errorf("cannot chmod %#o for %q: %w", cfg.UnixSocketFileMode, addr, err)
		}
	}

	if cfg.ListenerAddrFunc != nil {
		cfg.ListenerAddrFunc(listener.Addr())
	}

	returned = true
	return listener, nil
}

// isAbstractSocket reports whether addr names a socket in Linux's abstract namespace, see unix(7).
// The net package takes a leading '@' for the NUL byte that starts such a name.
func isAbstractSocket(addr string) bool {
	return (runtime.GOOS == "linux" || runtime.GOOS == "android") &&
		addr != "" && (addr[0] == '@' || addr[0] == 0)
}

// isUnixNetwork reports whether the network of a listener is a unix socket. Listen only creates "unix"
// ones, but a listener passed to Listener can also be "unixpacket".
func isUnixNetwork(network string) bool {
	return network == NetworkUnix || network == "unixpacket"
}

func (app *App) printMessages(cfg *ListenConfig, listenData *ListenData) {
	app.startupMessage(listenData, cfg)

	if cfg.EnablePrintRoutes {
		app.printRoutesMessage()
	}
}

// prepareListenData creates a ListenData instance populated with the application metadata.
func (app *App) prepareListenData(addr string, isTLS bool, cfg *ListenConfig, childPIDs []int) *ListenData { //revive:disable-line:flag-parameter // Accepting a bool param named isTLS is fine here
	var host, port string
	if isUnixNetwork(cfg.ListenerNetwork) {
		host = addr // a socket has no port, and its name may contain a colon
	} else {
		host, port = hostname.SplitPort(utils.TrimSpace(addr))
	}
	if host == "" {
		if cfg.ListenerNetwork == NetworkTCP6 {
			host = "[::1]"
		} else {
			host = globalIpv4Addr
		}
	}

	processCount := 1
	if cfg.EnablePrefork {
		processCount = runtime.GOMAXPROCS(0)
	}

	var clonedPIDs []int
	if len(childPIDs) > 0 {
		clonedPIDs = slices.Clone(childPIDs)
	}

	return &ListenData{
		Host:         host,
		Port:         port,
		Version:      Version,
		AppName:      app.config.AppName,
		ColorScheme:  app.config.ColorScheme,
		ChildPIDs:    clonedPIDs,
		HandlerCount: int(app.handlersCount),
		ProcessCount: processCount,
		PID:          os.Getpid(),
		TLS:          isTLS,
		Prefork:      cfg.EnablePrefork,
	}
}

// startupMessage renders the startup banner using the provided listener metadata and configuration.
func (app *App) startupMessage(listenData *ListenData, cfg *ListenConfig) {
	preData := newPreStartupMessageData(listenData)
	colors := listenData.ColorScheme

	out := colorable.NewColorableStdout()
	if os.Getenv("TERM") == "dumb" || os.Getenv("NO_COLOR") == "1" || (!isatty.IsTerminal(os.Stdout.Fd()) && !isatty.IsCygwinTerminal(os.Stdout.Fd())) {
		out = colorable.NewNonColorable(os.Stdout)
	}

	// Add default entries
	scheme := schemeHTTP
	if listenData.TLS {
		scheme = schemeHTTPS
	}

	switch {
	case isUnixNetwork(cfg.ListenerNetwork):
		// The address has no scheme that tells whether the socket serves TLS
		suffix := ""
		if listenData.TLS {
			suffix = " (TLS)"
		}
		preData.AddInfo("server_address", "Server started on", fmt.Sprintf("%sunix:%s%s%s", colors.Blue, listenData.Host, colors.Reset, suffix), 10)
	case listenData.Host == globalIpv4Addr:
		preData.AddInfo("server_address", "Server started on", fmt.Sprintf("%s%s://127.0.0.1:%s%s (bound on host 0.0.0.0 and port %s)",
			colors.Blue, scheme, listenData.Port, colors.Reset, listenData.Port), 10)
	default:
		preData.AddInfo("server_address", "Server started on", fmt.Sprintf("%s%s://%s:%s%s",
			colors.Blue, scheme, listenData.Host, listenData.Port, colors.Reset), 10)
	}

	if listenData.AppName != "" {
		preData.AddInfo("app_name", "Application name", fmt.Sprintf("\t%s%s%s", colors.Blue, listenData.AppName, colors.Reset), 9)
	}

	preData.AddInfo("total_handlers", "Total handlers", fmt.Sprintf("\t%s%d%s", colors.Blue, listenData.HandlerCount, colors.Reset), 8)

	if listenData.Prefork {
		preData.AddInfo("prefork", "Prefork", fmt.Sprintf("\t\t%sEnabled%s", colors.Blue, colors.Reset), 7)
	} else {
		preData.AddInfo("prefork", "Prefork", fmt.Sprintf("\t\t%sDisabled%s", colors.Red, colors.Reset), 6)
	}

	preData.AddInfo("pid", "PID", fmt.Sprintf("\t\t%s%d%s", colors.Blue, listenData.PID, colors.Reset), 5)

	preData.AddInfo("process_count", "Total process count", fmt.Sprintf("%s%d%s", colors.Blue, listenData.ProcessCount, colors.Reset), 4)

	if err := app.hooks.executeOnPreStartupMessageHooks(preData); err != nil {
		log.Errorf("failed to call pre startup message hook: %v", err)
	}

	disabled := cfg.DisableStartupMessage
	isChild := IsChild()
	prevented := preData != nil && preData.PreventDefault

	defer func() {
		postData := newPostStartupMessageData(listenData, disabled, isChild, prevented)
		if err := app.hooks.executeOnPostStartupMessageHooks(postData); err != nil {
			log.Errorf("failed to call post startup message hook: %v", err)
		}
	}()

	if preData == nil || disabled || isChild || prevented {
		return
	}

	if preData.BannerHeader != "" {
		header := preData.BannerHeader
		fmt.Fprint(out, header)
		if !strings.HasSuffix(header, "\n") {
			fmt.Fprintln(out)
		}
	} else {
		fmt.Fprintf(out, "%s\n", fmt.Sprintf(figletFiberText, colors.Red+"v"+listenData.Version+colors.Reset))
		fmt.Fprintln(out, strings.Repeat("-", 50))
	}

	printStartupEntries(out, &colors, preData.entries)

	app.logServices(app.servicesStartupCtx(), out, &colors)

	if listenData.Prefork && len(listenData.ChildPIDs) > 0 {
		fmt.Fprintf(out, "%sINFO%s Child PIDs: \t\t%s", colors.Green, colors.Reset, colors.Blue)

		totalPIDs := len(listenData.ChildPIDs)
		rowTotalPidCount := 10

		for i := 0; i < totalPIDs; i += rowTotalPidCount {
			start := i
			end := min(i+rowTotalPidCount, totalPIDs)

			for idx, pid := range listenData.ChildPIDs[start:end] {
				fmt.Fprintf(out, "%d", pid)
				if idx+1 != len(listenData.ChildPIDs[start:end]) {
					fmt.Fprint(out, ", ")
				}
			}
			fmt.Fprintf(out, "\n%s", colors.Reset)
		}
	}

	fmt.Fprintf(out, "\n%s", colors.Reset)
}

func printStartupEntries(out io.Writer, colors *Colors, entries []startupMessageEntry) {
	// Sort entries by priority (higher priority first)
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].priority > entries[j].priority
	})

	for _, entry := range entries {
		var label string
		var color string
		switch entry.level {
		case StartupMessageLevelWarning:
			label, color = "WARN", colors.Yellow
		case StartupMessageLevelError:
			label, color = errString, colors.Red
		default:
			label, color = "INFO", colors.Green
		}

		fmt.Fprintf(out, "%s%s%s %s: \t%s%s%s\n", color, label, colors.Reset, entry.title, colors.Blue, entry.value, colors.Reset)
	}
}

// printRoutesMessage print all routes with method, path, name and handlers
// in a format of table, like this:
// method | path | name      | handlers
// GET    | /    | routeName | github.com/gofiber/fiber/v3.emptyHandler
// HEAD   | /    |           | github.com/gofiber/fiber/v3.emptyHandler
func (app *App) printRoutesMessage() {
	// ignore child processes
	if IsChild() {
		return
	}

	// Alias colors
	colors := app.config.ColorScheme

	var routes []RouteMessage
	for _, routeStack := range app.stack {
		for _, route := range routeStack {
			var newRoute RouteMessage
			newRoute.name = route.Name
			newRoute.method = route.Method
			newRoute.path = route.Path
			for _, handler := range route.Handlers {
				newRoute.handlers += runtime.FuncForPC(reflect.ValueOf(handler).Pointer()).Name() + " "
			}
			routes = append(routes, newRoute)
		}
	}

	out := colorable.NewColorableStdout()
	if os.Getenv("TERM") == "dumb" || os.Getenv("NO_COLOR") == "1" || (!isatty.IsTerminal(os.Stdout.Fd()) && !isatty.IsCygwinTerminal(os.Stdout.Fd())) {
		out = colorable.NewNonColorable(os.Stdout)
	}

	w := tabwriter.NewWriter(out, 1, 1, 1, ' ', 0)
	// Sort routes by path
	sort.SliceStable(routes, func(i, j int) bool {
		return routes[i].path < routes[j].path
	})

	fmt.Fprintf(w, "%smethod\t%s| %spath\t%s| %sname\t%s| %shandlers\t%s\n", colors.Blue, colors.White, colors.Green, colors.White, colors.Cyan, colors.White, colors.Yellow, colors.Reset)
	fmt.Fprintf(w, "%s------\t%s| %s----\t%s| %s----\t%s| %s--------\t%s\n", colors.Blue, colors.White, colors.Green, colors.White, colors.Cyan, colors.White, colors.Yellow, colors.Reset)

	for _, route := range routes {
		fmt.Fprintf(w, "%s%s\t%s| %s%s\t%s| %s%s\t%s| %s%s%s\n", colors.Blue, route.method, colors.White, colors.Green, route.path, colors.White, colors.Cyan, route.name, colors.White, colors.Yellow, route.handlers, colors.Reset)
	}

	_ = w.Flush() //nolint:errcheck // It is fine to ignore the error here
}

// serve hands ln to fasthttp through run. Every Serve of Listen, Listener and a prefork child
// goes through here: without run.wrap, a shutdown that ran before Serve registered ln would
// leave Serve running for ever.
func (app *App) serve(run *gracefulRun, ln net.Listener) error {
	if run.http2Streams > 0 {
		server := app.newHTTP2Server(run.http2Streams)
		server.addr = ln.Addr().String()
		go func() { _ = server.server.Serve(server) }() //nolint:errcheck // it ends with the shutdown below
		// Serve returns once ln is closed, whatever shuts the server down, and does not wait for the connections.
		defer server.shutdown()

		app.mutex.Lock()
		run.http2 = server
		app.mutex.Unlock()
	}
	return app.server.Serve(run.wrap(ln))
}

// gracefulRun is one run of the app: a Listen or Listener call, or a prefork child, from the
// moment it has its listener until it returns, or the prefork master while it supervises. The
// app keeps its runs, from startRun to stopAndWait, and every shutdown drains the runs it finds,
// whether Shutdown, ShutdownWithTimeout, ShutdownWithContext or a GracefulContext started it. A
// run whose ListenConfig has a GracefulContext also watches it.
//
// fasthttp's Shutdown closes only the listeners Serve has already registered, so one that
// runs during startup closes nothing and the Serve that follows would never return. wrap
// therefore wraps the listener so that it stops Serve itself.
type gracefulRun struct {
	app *App
	// stop ends the watch of the context and reports whether it did so before the shutdown began.
	// It is nil when the run watches no GracefulContext.
	stop func() bool
	// done is closed when the shutdown the watch started has finished.
	done chan struct{}
	// listener is set once the run serves it, which the prefork master never does.
	listener atomic.Pointer[gracefulListener]
	// master is set in the run of a prefork master. A shutdown of the app stops its children.
	master *preforkMaster
	// http2 serves the HTTP/2 connections, from when the run serves. Guarded by app.mutex.
	http2 *http2Server
	// draining is set once a shutdown begins to stop the server from accepting: after the
	// OnPreShutdown hooks and the ShutdownDelay, right before fasthttp is told to close its
	// listeners. A run that takes the shutdown an earlier one left for it starts with it set.
	draining atomic.Bool
	// keptShutdown tells whether the run took, in startRun, a shutdown kept for it. Unlike draining,
	// no later shutdown sets it, so the prefork master can tell that it was stopped before it started.
	keptShutdown bool
	// http2Streams is the MaxConcurrentStreams of its ListenConfig, or 0 without HTTP2.
	http2Streams int
	// delay is the ShutdownDelay of its ListenConfig.
	delay time.Duration
}

// shutdownDelayLocked returns the delay of a shutdown that begins now. The server stops as a whole,
// so this is the longest ShutdownDelay of the runs that serve. A run that is still starting up does
// not count, because no load balancer sends it requests. A draining run has already had its delay.
// The caller holds app.mutex.
func (app *App) shutdownDelayLocked() time.Duration {
	var delay time.Duration
	for run := range app.runs {
		if run.listener.Load() != nil && !run.draining.Load() {
			delay = max(delay, run.delay)
		}
	}
	return delay
}

// keptShutdownWarning is what a run that takes a kept shutdown logs. The call returns without
// serving, which a caller who did not mean to stop it, such as one that retries Listen after a
// cleanup Shutdown, would otherwise not see.
const keptShutdownWarning = "[Shutdown] A Shutdown called while no Listen or Listener call was running " +
	"stops this one, which returns without serving."

// startRun starts a run of the app and, when cfg has a GracefulContext, the watch of it, unless the
// run takes a kept shutdown, which it logs. The holder defers stopAndWait and hands its listener to
// Serve only through App.serve.
func (app *App) startRun(cfg *ListenConfig) *gracefulRun {
	g := &gracefulRun{app: app}
	g.start(cfg)

	return g
}

func (g *gracefulRun) start(cfg *ListenConfig) {
	app := g.app
	g.delay = cfg.ShutdownDelay
	if cfg.HTTP2 {
		g.http2Streams = cfg.MaxConcurrentStreams
	}

	app.mutex.Lock()
	if app.runs == nil {
		app.runs = make(map[*gracefulRun]struct{})
	}
	// The shutdowns of a prefork child share their hooks until the app serves again. If the last one found no run, it
	// stops this one, so they still share them.
	if hooks := app.childHooks; hooks != nil && len(app.runs) == 0 {
		if !hooks.forNextRun {
			app.childHooks = nil
		}
		hooks.forNextRun = false
	}
	app.runs[g] = struct{}{}
	// A shutdown that found no run left itself for the next one: this run.
	if app.shutdownPending {
		app.shutdownPending = false
		g.keptShutdown = true
		g.beginDraining()
	}
	app.mutex.Unlock()

	if g.keptShutdown {
		log.Warn(keptShutdownWarning)
	}

	// The run is kept before the watch starts, so that a shutdown the context starts finds it. A run
	// that took a kept shutdown watches nothing: that shutdown has stopped the app already, and a
	// context that is done would run the shutdown hooks a second time.
	if cfg.GracefulContext != nil && !g.keptShutdown {
		g.done = make(chan struct{})
		// The closure keeps the timeout, not the whole config.
		timeout := cfg.ShutdownTimeout
		g.stop = context.AfterFunc(cfg.GracefulContext, func() {
			defer close(g.done)
			g.shutdown(timeout)
		})
	}
}

// stopAndWait stops watching the context, waits out a shutdown the watch has begun and ends the
// run. Serve returns once the listener closes, but the holder must not hand control back while
// that shutdown is still draining. It reports whether the watch had begun one.
func (g *gracefulRun) stopAndWait() bool {
	begun := g.stop != nil && !g.stop()
	if begun {
		<-g.done
	}

	g.app.mutex.Lock()
	delete(g.app.runs, g)
	g.app.mutex.Unlock()

	return begun
}

// wrap returns what to hand to Serve in place of ln.
func (g *gracefulRun) wrap(ln net.Listener) net.Listener {
	wrapped := &gracefulListener{Listener: ln, draining: &g.draining}
	g.listener.Store(wrapped)
	return wrapped
}

// beginDraining records that a shutdown is about to stop the server from accepting.
func (g *gracefulRun) beginDraining() {
	g.draining.Store(true)
}

// beginDrainingLocked tells the runs of the app that the shutdown is about to stop the server from
// accepting. A shutdown that finds no run, here or when it began (keep), leaves itself for the next
// run, which takes it in startRun: a Shutdown right after `go app.Listen(...)` can come before
// Listen has even started. A shutdown that finds a run leaves nothing: a run that starts after it
// cannot be told from one that serves the app again. The caller holds app.mutex.
func (app *App) beginDrainingLocked(keep bool) { //nolint:revive // flag-parameter: decided before the hooks run
	if len(app.runs) == 0 {
		if keep {
			app.shutdownPending = true
		}
		return
	}
	for run := range app.runs {
		run.beginDraining()
	}
}

// closeDraining closes the listeners of the draining runs. A shutdown that leaves the server to another one calls it,
// because that one may not have closed them yet. No shutdown may return while the server still accepts connections.
func (app *App) closeDraining() {
	app.mutex.Lock()
	var listeners []*gracefulListener
	for run := range app.runs {
		if ln := run.listener.Load(); ln != nil && run.draining.Load() {
			listeners = append(listeners, ln)
		}
	}
	app.mutex.Unlock()

	for _, ln := range listeners {
		_ = ln.Close() //nolint:errcheck // the other shutdown gets the same error from the server, and returns it
	}
}

// shutdown is the shutdown the context asks for. It waits up to timeout for the connections to
// drain, or without a limit when timeout is not positive. The ShutdownDelay does not count. If the
// master of a prefork child asks for it, only the master limits it.
func (g *gracefulRun) shutdown(timeout time.Duration) {
	// The OnPostShutdown hooks are fired by the shutdown with the real error, so we must not
	// fire them again here or they would run twice. That error is already delivered to those
	// hooks, so it is intentionally ignored here.
	stop, giveUp := preforkPipe()
	if stop.Err() != nil {
		timeout = 0
	}
	_ = g.app.runShutdown(giveUp, timeout, false) //nolint:errcheck // error is delivered to OnPostShutdown hooks
}

// gracefulListener ends Serve once a shutdown of the app is draining, that is, has begun to stop
// the server from accepting, however early that is.
//
// Serve registers a listener before it first accepts on it, and the shutdown sets draining
// before it closes the registered listeners. So either the shutdown finds the listener and
// closes it, or Accept finds draining set: no shutdown can fall between the two.
type gracefulListener struct {
	net.Listener
	draining *atomic.Bool
	closeErr error
	once     sync.Once
}

// Accept refuses once the shutdown is draining, and closes the listener as the shutdown
// would have. net.ErrClosed is the error Serve takes for a closed listener and returns nil
// on, as it does after a shutdown. Until then Accept keeps accepting, as the OnPreShutdown
// hooks run while the server still serves.
func (l *gracefulListener) Accept() (net.Conn, error) {
	if l.draining.Load() {
		// Close keeps its first result for a later Close, such as the one Shutdown makes when it
		// finds the listener. When it does not, because Serve started after the shutdown, nothing
		// else reports a failure, so the close that Accept makes logs one, once.
		l.once.Do(func() {
			l.closeListener()

			if l.closeErr != nil {
				log.Errorf("failed to close the listener: %v", l.closeErr)
			}
		})

		return nil, net.ErrClosed
	}

	return l.Listener.Accept() //nolint:wrapcheck // fasthttp inspects this error itself, so it must not be wrapped
}

// Close closes the listener once, so that Shutdown closing it after Accept did still
// succeed instead of passing a closed-listener error to OnPostShutdown.
func (l *gracefulListener) Close() error {
	l.once.Do(l.closeListener)

	return l.closeErr
}

func (l *gracefulListener) closeListener() {
	l.closeErr = l.Listener.Close()
}
