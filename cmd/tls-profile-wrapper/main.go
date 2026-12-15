// Copyright The prometheus-operator Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	configv1 "github.com/openshift/api/config/v1"
	configclientset "github.com/openshift/client-go/config/clientset/versioned"
	"github.com/openshift/library-go/pkg/crypto"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

const admissionWebhookBinaryPath = "/bin/admission-webhook"

const (
	// apiServerConfigName is the name of the cluster-scoped APIServer
	// resource holding the TLS security profile.
	apiServerConfigName = "cluster"

	tlsCipherSuitesFlag = "--web.tls-cipher-suites="
	tlsMinVersionFlag   = "--web.tls-min-version="

	// The admission webhook supports only TLS versions >= 1.2.
	minSupportedTLSVersion = tls.VersionTLS12
)

// main is a minimal wrapper which reads the cluster TLS profile from the
// OpenShift API and starts the upstream admission-webhook binary with the
// proper CLI arguments honoring the current TLS profile.
//
// The mapping between the cluster TLS profile and the CLI arguments is taken
// from https://github.com/openshift/cluster-monitoring-operator/blob/main/pkg/manifests/manifests.go
// (more specifically from the PrometheusOperatorAdmissionWebhookDeployment() function).
//
// All command-line arguments given to the wrapper are passed through to the
// admission-webhook binary. TLS arguments derived from the cluster profile
// override any TLS arguments given on the command line.
func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil)).With("component", "tls-profile-wrapper")

	if err := run(logger); err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			os.Exit(exitCode(exitErr))
		}
		logger.Error("wrapper failed", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	// Setup OpenShift client using the in-cluster configuration.
	restConfig, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("failed to load in-cluster configuration: %w", err)
	}

	client, err := configclientset.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("failed to create OpenShift config client: %w", err)
	}

	// Read the TLS profile from the cluster.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	apiServer, err := client.ConfigV1().APIServers().Get(ctx, apiServerConfigName, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to get APIServer %q: %w", apiServerConfigName, err)
		}
		logger.Info("API server configuration not found, assuming default cluster TLS profile")
		apiServer = &configv1.APIServer{}
	}

	profile, profileType := tlsProfileSpec(apiServer)

	minVersion, err := minTLSVersion(profile)
	if err != nil {
		return err
	}

	args := os.Args[1:]
	args = append(
		args,
		fmt.Sprintf("%s=%s", tlsMinVersionFlag, minVersion),
		fmt.Sprintf("%s=%s", tlsCipherSuitesFlag, strings.Join(crypto.OpenSSLToIANACipherSuites(tlsCiphers(profile)), ",")),
	)

	// Fork the process to launch the admission-webhook binary with the proper TLS arguments.
	logger.Info("starting admission webhook", "tls_profile", profileType)
	return runChild(admissionWebhookBinaryPath, args)
}

// tlsProfileSpec returns the effective TLS profile spec and type for the
// APIServer resource, defaulting to the Intermediate profile.
func tlsProfileSpec(apiServer *configv1.APIServer) (configv1.TLSProfileSpec, configv1.TLSProfileType) {
	defaultProfile := *configv1.TLSProfiles[configv1.TLSProfileIntermediateType]
	if apiServer == nil || apiServer.Spec.TLSSecurityProfile == nil {
		return defaultProfile, configv1.TLSProfileIntermediateType
	}

	profile := apiServer.Spec.TLSSecurityProfile
	if profile.Type != configv1.TLSProfileCustomType {
		if spec, ok := configv1.TLSProfiles[profile.Type]; ok {
			return *spec, profile.Type
		}
		return defaultProfile, configv1.TLSProfileIntermediateType
	}

	if profile.Custom != nil {
		return profile.Custom.TLSProfileSpec, configv1.TLSProfileCustomType
	}

	return defaultProfile, configv1.TLSProfileIntermediateType
}

// tlsCiphers returns the OpenSSL cipher names of the profile, defaulting to
// the ciphers of the Intermediate profile.
func tlsCiphers(profile configv1.TLSProfileSpec) []string {
	if len(profile.Ciphers) == 0 {
		return configv1.TLSProfiles[configv1.TLSProfileIntermediateType].Ciphers
	}
	return profile.Ciphers
}

// minTLSVersion returns the minimum TLS version of the profile (defaulting to
// the Intermediate profile), enforcing the minimum version supported by the
// admission webhook.
func minTLSVersion(profile configv1.TLSProfileSpec) (string, error) {
	v := string(profile.MinTLSVersion)
	if v == "" {
		v = string(configv1.TLSProfiles[configv1.TLSProfileIntermediateType].MinTLSVersion)
	}

	id, err := crypto.TLSVersion(v)
	if err != nil {
		return "", fmt.Errorf("invalid minimum TLS version %q: %w", v, err)
	}

	if id < minSupportedTLSVersion {
		return crypto.TLSVersionToNameOrDie(minSupportedTLSVersion), nil
	}

	return v, nil
}

// runChild starts the binary as a child process, forwards termination signals
// to it and waits for its completion.
func runChild(path string, args []string) error {
	cmd := exec.Command(path, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()

	// Register the signal handler before starting the child to avoid missing
	// signals received in between.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(sigCh)

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start %s: %w", path, err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	for {
		select {
		case sig := <-sigCh:
			_ = cmd.Process.Signal(sig)
		case err := <-done:
			return err
		}
	}
}

// exitCode returns the exit code to propagate for a terminated child process.
func exitCode(err *exec.ExitError) int {
	if status, ok := err.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	if code := err.ExitCode(); code >= 0 {
		return code
	}
	return 1
}
