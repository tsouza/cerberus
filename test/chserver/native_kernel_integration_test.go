//go:build integration

package chserver

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/testcontainers/testcontainers-go"

	"github.com/tsouza/cerberus/internal/chclient"
	"github.com/tsouza/cerberus/internal/chopt"
	"github.com/tsouza/cerberus/internal/xcerb"
)

// nativeKernelBuilds are the builds the native kernel canary runs on: the
// first line that can run a kernel and later ones, and a build that crashes on
// an empty UDF result (ClickHouse#112182), on which the canary refuses a
// kernel that is installed.
var nativeKernelBuilds = []struct {
	image string
	runs  bool
}{
	{"clickhouse/clickhouse-server:26.6.8.7-alpine", true},
	{"clickhouse/clickhouse-server:26.7.1.1315-alpine", false},
	{"clickhouse/clickhouse-server:26.8.36.3-alpine", true},
	{"clickhouse/clickhouse-server:26.10.2.103-alpine", true},
}

// webAssemblyConfig turns on the experimental WebAssembly UDFs.
const webAssemblyConfig = "testdata/webassembly.xml"

// otherModuleName is the module installKernel registers a function from that
// is not this build's.
const otherModuleName = "other"

// installModule stores code as the WebAssembly module name.
func (s *server) installModule(ctx context.Context, t *testing.T, name string, code []byte) {
	t.Helper()
	s.exec(ctx, t, fmt.Sprintf("INSERT INTO system.webassembly_modules (name, code) SELECT '%s', unhex('%s')", name, hex.EncodeToString(code)))
}

// createKernel registers k's function from module, as an operator does. A
// digest pins the module's hash; "" leaves it out.
func (s *server) createKernel(ctx context.Context, t *testing.T, k xcerb.Kernel, module, digest string) {
	t.Helper()
	hash := ""
	if digest != "" {
		hash = "SHA256_HASH '" + digest + "' "
	}
	s.exec(ctx, t, fmt.Sprintf("CREATE FUNCTION %s LANGUAGE WASM FROM '%s' :: '%s' "+
		"ARGUMENTS (phis Array(Float64), counts Array(Float64), bounds Array(Float64)) RETURNS Array(Float64) "+
		"ABI BUFFERED_V1 DETERMINISTIC %sSETTINGS serialization_format = 'RowBinary'",
		k.Function(), module, k.Export(), hash))
}

// requireKernelVerdict runs k's canary through the fleet probe as the
// unprivileged query user over both protocols, and fails the test unless the
// verdict is want, with a reason saying why when it is a refusal.
func (s *server) requireKernelVerdict(ctx context.Context, t *testing.T, k xcerb.Kernel, state string, want chopt.Capability, why string) {
	t.Helper()
	for protocol, addr := range map[clickhouse.Protocol]string{clickhouse.Native: s.addr, clickhouse.HTTP: s.httpAddr} {
		var reasons []string
		canary := k.Canary(func(node chclient.FleetNode, reason error) {
			reasons = append(reasons, node.ID+": "+reason.Error())
		})
		cfg := canaryConfig(addr)
		cfg.Protocol = protocol
		pass := chclient.ProbeFleet(ctx, cfg, "", nil, canary)
		if got := chclient.NewFleetMemory().Observe(pass).Capability(k.Feature()); got != want {
			t.Errorf("%s, %s, over %s: verdict %s (%q); want %s", s.image, state, protocol, got, reasons, want)
		}
		if len(pass.Nodes) == 0 {
			t.Fatalf("%s, over %s: the pass read no server", s.image, protocol)
		}
		if want == chopt.CapabilityAvailable {
			if len(reasons) != 0 {
				t.Errorf("%s, %s, over %s: refused for %q; want no reason", s.image, state, protocol, reasons)
			}
			continue
		}
		if len(reasons) != 1 || !strings.HasPrefix(reasons[0], pass.Nodes[0].ID+": ") || !strings.Contains(reasons[0], why) {
			t.Errorf("%s, %s, over %s: refused for %q; want the server named and %q", s.image, state, protocol, reasons, why)
		}
	}
}

// TestNativeKernelCanary_AcrossBuilds takes a server through the states an
// operator can leave it in: no kernel, a function from another module, one
// registered without its digest, and this build's kernel. Only the last is
// verified, on the builds that can run it, by a user with no grant.
func TestNativeKernelCanary_AcrossBuilds(t *testing.T) {
	ctx := context.Background()
	k := xcerb.HistogramQuantile
	for _, build := range nativeKernelBuilds {
		t.Run(strings.TrimPrefix(build.image, "clickhouse/clickhouse-server:"), func(t *testing.T) {
			s := startServer(ctx, t, build.image, testcontainers.WithFiles(testcontainers.ContainerFile{
				HostFilePath:      webAssemblyConfig,
				ContainerFilePath: "/etc/clickhouse-server/config.d/webassembly.xml",
				FileMode:          0o644,
			}))
			s.exec(ctx, t, "CREATE USER "+canaryUser+" IDENTIFIED BY '"+canaryPassword+"'")
			s.requireKernelVerdict(ctx, t, k, "no kernel", chopt.CapabilityForbidden, "the server has no function "+k.Function())

			// The module with an empty custom section answers as it does and
			// has another digest.
			s.installModule(ctx, t, otherModuleName, append(xcerb.Module(), 0, 1, 0))
			s.createKernel(ctx, t, k, otherModuleName, "")
			s.requireKernelVerdict(ctx, t, k, "another module", chopt.CapabilityForbidden, "is registered without SHA256_HASH")
			s.exec(ctx, t, "DROP FUNCTION "+k.Function())

			s.installModule(ctx, t, "xcerb", xcerb.Module())
			s.createKernel(ctx, t, k, "xcerb", xcerb.Digest())
			if !build.runs {
				s.requireKernelVerdict(ctx, t, k, "installed", chopt.CapabilityForbidden, "cannot run "+k.Feature())
				return
			}
			s.requireKernelVerdict(ctx, t, k, "installed", chopt.CapabilityAvailable, "")
			s.exec(ctx, t, "DROP FUNCTION "+k.Function())
			s.requireKernelVerdict(ctx, t, k, "dropped", chopt.CapabilityForbidden, "the server has no function "+k.Function())
		})
	}
}
