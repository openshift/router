// resync-agent supervises a test router and observes its files without exec or port forwarding.
package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// observer exposes boolean file observations and container accounting only.
type observer struct {
	root      string
	namespace string
	binarySHA string
}

// namespacePattern prevents a namespace from becoming a filesystem path.
var namespacePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

// publicCertificate omits all private-key blocks from a router PEM.
func publicCertificate(contents []byte) []byte {
	for len(contents) != 0 {
		block, rest := pem.Decode(contents)
		if block == nil {
			return nil
		}
		if block.Type == "CERTIFICATE" {
			return pem.EncodeToMemory(block)
		}
		contents = rest
	}
	return nil
}

// check reads one fixed router output; callers cannot select an arbitrary path.
func (o observer) check(kind, value string) (bool, error) {
	if len(value) == 0 || len(value) > 4096 {
		return false, errors.New("invalid observation value")
	}
	var name string
	switch kind {
	case "host":
		name = "conf/os_http_be.map"
	case "endpoint":
		name = "conf/haproxy.config"
	case "certificate":
		if !namespacePattern.MatchString(o.namespace) {
			return false, errors.New("invalid test namespace")
		}
		name = "router/certs/" + o.namespace + ":r-000000.pem"
	default:
		return false, errors.New("unsupported observation kind")
	}
	contents, err := os.ReadFile(filepath.Join(o.root, name))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if kind == "certificate" {
		contents = publicCertificate(contents)
	}
	return strings.Contains(string(contents), value), nil
}

// accounting identifies observer overhead separately from the router metrics.
func accounting() map[string]interface{} {
	result := map[string]interface{}{"cpu_stat": nil}
	if body, err := os.ReadFile("/sys/fs/cgroup/cpu.stat"); err == nil {
		values := map[string]int64{}
		for _, line := range strings.Split(string(body), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 {
				if value, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					values[fields[0]] = value
				}
			}
		}
		result["cpu_stat"] = values
	}
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) == nil {
		result["observer_cpu_seconds"] = float64(usage.Utime.Sec+usage.Stime.Sec) + float64(usage.Utime.Usec+usage.Stime.Usec)/1e6
	}
	return result
}

// ServeHTTP returns no configuration, certificate contents, or credentials.
func (o observer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.Path {
	case "/check":
		present, err := o.check(r.URL.Query().Get("kind"), r.URL.Query().Get("value"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "observation unavailable"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]bool{"present": present})
	case "/status", "/cgroup":
		result := accounting()
		result["router_binary_sha256"] = o.binarySHA
		result["observer_time"] = time.Now().UTC().Format(time.RFC3339Nano)
		_ = json.NewEncoder(w).Encode(result)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// createCertificate writes a private fixture with SANs for both test namespaces.
func createCertificate(stem string, namespaces []string) error {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return err
	}
	cert := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "resync.example.test"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(7 * 24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	for _, namespace := range namespaces {
		if !namespacePattern.MatchString(namespace) {
			return errors.New("invalid test namespace")
		}
		cert.DNSNames = append(cert.DNSNames, "*."+namespace+".example.test")
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		return err
	}
	if err := os.WriteFile(stem+".key", pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0600); err != nil {
		return err
	}
	return os.WriteFile(stem+".crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600)
}

// run supervises the unchanged router executable in its original container.
func run(args []string) error {
	if len(args) == 0 {
		return errors.New("router command required")
	}
	contents, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	digest := sha256.Sum256(contents)
	o := observer{root: "/var/lib/haproxy", namespace: os.Getenv("RESYNC_TEST_NAMESPACE"), binarySHA: hex.EncodeToString(digest[:])}
	server := &http.Server{Addr: ":8181", Handler: o, ReadHeaderTimeout: 5 * time.Second}
	listenerError := make(chan error, 1)
	go func() { listenerError <- server.ListenAndServe() }()
	command := exec.Command(args[0], args[1:]...)
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if err := command.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	select {
	case err = <-done:
	case <-signals:
		_ = command.Process.Signal(syscall.SIGTERM)
		err = <-done
	case err = <-listenerError:
		_ = command.Process.Signal(syscall.SIGTERM)
		<-done
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	return err
}

// main selects certificate preparation or router supervision.
func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "expected run or certificate")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "run":
		err = run(os.Args[2:])
	case "certificate":
		flags := flag.NewFlagSet("certificate", flag.ExitOnError)
		stem := flags.String("out-stem", "", "fixture output path")
		namespaces := flags.String("namespaces", "", "comma-separated test namespaces")
		_ = flags.Parse(os.Args[2:])
		if *stem == "" || *namespaces == "" {
			err = errors.New("output and namespaces required")
		} else {
			err = createCertificate(*stem, strings.Split(*namespaces, ","))
		}
	default:
		err = errors.New("unsupported command")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
