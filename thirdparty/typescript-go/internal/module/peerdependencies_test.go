package module

import (
	"testing"

	"github.com/microsoft/typescript-go/internal/core"
	"github.com/microsoft/typescript-go/internal/vfs"
	"github.com/microsoft/typescript-go/internal/vfs/vfstest"
)

type testResolutionHost struct{ fs vfs.FS }

func (h testResolutionHost) FS() vfs.FS                  { return h.fs }
func (h testResolutionHost) GetCurrentDirectory() string { return "/proj" }

// The peer dependencies suffixed to a package ID must not depend on map
// iteration order: the package ID deduplicates identical copies of a package
// (pnpm installs one per set of peers), so an unstable suffix made copies merge
// in some runs and not in others, and the program varied between runs.
func TestPackageIdPeerDependenciesAreSorted(t *testing.T) {
	t.Parallel()
	fs := vfstest.FromMap(map[string]string{
		"/proj/index.ts": `import "pkg"`,
		"/proj/node_modules/pkg/package.json": `{"name":"pkg","version":"1.0.0","types":"index.d.ts",
			"peerDependencies":{"vue":"*","vite":"*","@vue/compiler-sfc":"*","alpha":"*","zeta":"*"}}`,
		"/proj/node_modules/pkg/index.d.ts":                 `export {}`,
		"/proj/node_modules/vue/package.json":               `{"name":"vue","version":"3.5.43"}`,
		"/proj/node_modules/vite/package.json":              `{"name":"vite","version":"8.2.4"}`,
		"/proj/node_modules/@vue/compiler-sfc/package.json": `{"name":"@vue/compiler-sfc","version":"3.5.43"}`,
		"/proj/node_modules/alpha/package.json":             `{"name":"alpha","version":"1.0.0"}`,
		"/proj/node_modules/zeta/package.json":              `{"name":"zeta","version":"2.0.0"}`,
	}, true)
	options := &core.CompilerOptions{ModuleResolution: core.ModuleResolutionKindBundler, Module: core.ModuleKindESNext}
	const want = "+@vue/compiler-sfc@3.5.43+alpha@1.0.0+vite@8.2.4+vue@3.5.43+zeta@2.0.0"
	for range 50 {
		resolver := NewResolver(testResolutionHost{fs}, options, "", "")
		resolved, _ := resolver.ResolveModuleName("pkg", "/proj/index.ts", core.ResolutionModeNone, nil)
		if !resolved.IsResolved() {
			t.Fatalf("pkg did not resolve")
		}
		if got := resolved.PackageId.PeerDependencies; got != want {
			t.Fatalf("PeerDependencies = %q, want %q", got, want)
		}
	}
}
