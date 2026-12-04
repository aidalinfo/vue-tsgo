# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.3.11] - 2026-12-04

### 🐛 Bug Fixes

- **"Excessively deep" errors (TS2589) no longer move from run to run** —
  every file was checked in its own task, all racing for their checker's
  lock, so the order files were checked in changed on each run, even with
  `--checkers 1`. That order decides which file first pays for instantiating
  a deep type, hence where TS2589 lands (myPromo: one run in two or three
  reported it in another composable). Each checker now checks its files in
  program order, like tsc.

## [0.3.10] - 2026-12-03

### ⚡ Performance

- **The Volar codegen cache can be kept between CI jobs** — its entries were
  keyed by absolute paths, and each CI job checks the project out at its own
  path, so a restored cache never matched. Keys are now relative to the
  checkout root, and an output that mentions that root is never cached.
  `GOLAR_VUE_CACHE_DIR` accepts a relative directory (e.g.
  `node_modules/.cache/vue-codegen`). On Pulse ERP an empty cache costs 3 to
  9 s of Parse time per typecheck.
- **The cache no longer grows forever** — entries unused for 14 days are
  deleted at the start of a run (in the background), as are temporary files
  left by an interrupted run. A hit refreshes the entry's age.

## [0.3.9] - 2026-12-03

### 🐛 Bug Fixes

- **`--checkers 2` also when little memory is free** — the 10 GiB threshold
  was compared with the RAM or cgroup limit only. A shared runner with a
  21 GiB cgroup and 4.5 GiB free kept tsgo's 4 checkers (4.4-4.7 GB peak on
  Pulse Mobile); the budget is now capped by the memory available at start.
  With `--extendedDiagnostics` or `VUE_GO_TSC_VERBOSE=1` the budget line shows
  the arguments the launcher added.

## [0.3.8] - 2026-12-03

### ⚡ Performance

- **Less memory by default** — measured on Pulse Mobile (400 components), the
  memory peak drops from 5.2-5.6 GB to 3.5-3.75 GB (vue-tsc: 4.4 GB on the
  same machine), for about 25 % more time. Nearly all of it is tsgo's Go heap,
  so the launcher now:
  - sets `GOGC=50` when neither `GOGC` nor `GOMEMLIMIT` is set: the resident
    memory stays near 1.3x the live heap instead of 1.5x;
  - passes `--checkers 2` when the memory budget of the run (RAM or cgroup
    limit, shared between concurrent runs) is under 10 GiB, unless
    `--checkers` or `--singleThreaded` is given: each of tsgo's 4 default
    checkers held ~0.33 GB;
  - starts at most 2 Volar codegen workers (was 4): one was as fast as three.

## [0.3.7] - 2026-12-03

### 🐛 Bug Fixes

- **Errors on kebab-case props point at the prop name** — Volar maps a
  camelized prop (`:quick-links` checked as `quickLinks`) through one mapping
  with several offsets. They were flattened, so an error fell back on the
  boundary mapping and pointed at the `:`. The plugin now sends which mappings
  belong together and tsgo translates them as Volar does.
- **`-b` builds one project at a time by default** — like `tsc -b`. tsgo built
  the referenced projects in parallel: "excessively deep" errors (TS2589)
  changed from run to run, and memory grew with the number of projects
  (Nuxt 4: app, server, shared, node; 7.5 GiB instead of 5.2 GiB on Pulse
  Chat). Pass `--builders <n>` to build in parallel again.

## [0.3.6] - 2026-12-03

### 🐛 Bug Fixes

- **`.vue` errors right in build (`-b`) and `--incremental` modes** — the
  incremental program mapped the positions of `.vue` errors back to the source
  a second time when reading its cache: errors were dropped or reported at
  the wrong place (on Pulse Chat, which runs `-b`, 19 errors vue-tsc reports
  were missing). The cache now keeps generated-code positions, mapped once
  when reported; the parity check also runs `-b` and `--incremental`, cold
  and warm.
- **Same column on every run** — when several mappings matched an error, the
  one used depended on Go map order; the first one now wins, as in Volar.
- **`.tsbuildinfo` tied to the vue-go-tsc version** — the release binaries
  report `7.0.0-dev+vue-go-tsc.<version>`, so a build info written by another
  version is not reused.

## [0.3.5] - 2026-12-03

### 🐛 Bug Fixes

- **Template errors no longer lost with the Volar codegen** — the plugin masked
  every range of the generated code that no non-empty mapping covered. Volar
  maps some template constructs only through zero-length boundary points
  (`v-model` checked as `modelValue`, camelized props…), so their errors were
  dropped although vue-tsc reports them: 19 missing errors on Pulse Chat. A
  diagnostic is now dropped only when it does not map back, like vue-tsc's
  `transformDiagnostic`. The service-side length of each mapping is also sent
  again (a misspelt field made it fall back to the source length).
- **Codegen cache tied to the plugin** — cached Volar output is keyed by the
  plugin itself too, so an upgrade never reuses mappings from an older one.

## [0.3.4] - 2026-12-03

### 🐛 Bug Fixes

- **Same program on every run (`--incremental` can reuse its state)** — the
  package ID that deduplicates identical copies of a package listed its peer
  dependencies in Go map order. With pnpm, which installs one copy per set of
  peers, copies merged in some runs and not in others: on Pulse ERP, a
  `vue-router` declaration file (which augments `vue`) entered or left the
  program from one run to the next, so a warm `--incremental` run rechecked
  every file. The peers are now sorted, as upstream typescript-go does.
- **`aria-*` attributes are no longer camelized on components** (`--codegen=go`)
  — like Volar (`vueCompilerOptions.htmlAttributes` defaults to `['aria-*']`),
  `aria-label` is a fallthrough attribute, not the `ariaLabel` prop.
- **`.vue-global-types` written once, atomically** — with vue-tsc 2.x,
  `@vue/language-core` rewrote it each time a codegen thread started, while
  tsgo could be reading it. It is now rewritten only when its content changes,
  through a temporary file.

## [0.3.3] - 2026-12-03

### ⚡ Performance

- **Volar codegen memory no longer grows with the project** — `@vue/language-core`
  keeps every virtual code it creates in a registry, and the codegen worker
  never released them: each `.vue` file's codegen state stayed in the Node
  worker for the whole run (~0.3 MiB per SFC). With `@vue/language-core` 3.x,
  each file is now disposed (`disposeVirtualCode`) once its service code is
  sent to tsgo. Older versions (vue-tsc 2.x) have no way to release a file:
  the worker is then replaced by a fresh one every 500 files, its replacement
  started ahead so it loads in the background. Measured on the plugin with one
  worker and synthetic SFCs: 4,000 SFCs with vue-tsc 3.x used 1,751 MiB, now
  ~480 MiB; 2,000 SFCs with vue-tsc 2.2.12 used ~1,000 MiB, now ~585 MiB
  (about +0.5–1 s for the worker restarts). On the Pulse ERP typecheck job
  (vue-tsc 2.2.12, 1,831 SFCs, CI settings, 2 alternated runs each on one
  runner): job peak memory 6,345 → 5,397 MiB (−949 MiB, −15 %), Node peak
  1,377 → 746 MiB, same duration (+3.5 s of Node CPU for the restarts).
  The generated code is unchanged (identical diagnostics).
  Workers now send their responses through the main thread instead of their
  own stdout, so a recycled worker never loses its last response.

- **CI jobs no longer drop to one core** — unless `GOMAXPROCS` is set, the
  launcher sized it (and the Volar codegen workers) from the cores idle on the
  whole host. Inside a CI job on a runner busy with other jobs that sample is
  ~0, so a typecheck got `GOMAXPROCS=1` and a single codegen worker (seen in
  a Sève job: 10-core quota, 12-core host at load 12). Inside a cgroup with a
  memory limit or a CPU quota, the idle sample is now skipped: the kernel
  already shares the cores between jobs. The cgroup CPU quota (`cpu.max`,
  `cpu.cfs_quota_us`) now bounds `GOMAXPROCS`, as the Go runtime does for its
  own default. Developer machines keep the idle sample.

### ✨ Features

- **Resource budget line** — with `--diagnostics`, `--extendedDiagnostics` or
  `VUE_GO_TSC_VERBOSE=1`, the launcher prints the `GOMAXPROCS`, `GOMEMLIMIT`
  and Volar worker count it chose, and the cores, idle cores, concurrent runs,
  RAM and cgroup limit they came from. `docs/perf-ci.md` gathers the CI
  measurements on a large Nuxt app (where the memory and CPU go, measured
  levers, why not a Rust rewrite).

## [0.3.2] - 2026-11-11

### ⚡ Performance

- **~0.5 GiB less memory on large Vue projects** — the checker kept every
  synthetic property of a union or intersection twice: once in the cache
  without Object/Function augmentation, and again in the augmented cache
  (a copy TypeScript makes eagerly). Volar's generated code reduces large
  intersections in every SFC (e.g. `ComponentCustomProperties` with one
  member per Nuxt auto-import), so on Pulse ERP (1,831 SFCs) these maps
  held ~1.3 GiB, half of it the copy. The augmented lookup now falls back
  to the other cache instead: the same properties are created in the same
  order, so diagnostics are unchanged (byte-identical output on the parity
  fixtures). Measured on Pulse ERP: live heap 5.03 → 4.49 GiB, peak RSS
  6.00 → 5.50 GiB, run 2 min 32 s → 71 s.

### 🐛 Bug Fixes

- **No more GC death spiral under a container memory limit** — the default
  `GOMEMLIMIT` came from the RAM free when the run started; on a busy CI
  runner it fell below the heap a large project needs (4.1 GiB for ≥ 4.7 GiB
  live on Pulse ERP), and the Go GC then ran back to back for minutes. When
  the run has a cgroup memory limit, `GOMEMLIMIT` is now 90% of it (shared
  between concurrent runs, minus the Volar codegen's reserve).
- **cgroup limits set on a parent cgroup are detected** — CI jobs often limit
  the job's slice and leave the process's own cgroup unlimited, which
  `process.constrainedMemory()` does not see (10 GiB visible for an 8 GiB
  job). The launcher now walks the cgroup hierarchy (v1 and v2, `memory.max`
  and `memory.high`).

### ✨ Features

- **Memory watchdog for OOM-killed runs** — `VUE_GO_TSC_MEMWATCH=<dir>` writes
  a plain-text dump each time the process memory crosses a new multiple of
  `VUE_GO_TSC_MEMWATCH_STEP` (default `1GiB`): Go runtime memory breakdown,
  every goroutine's stack, and the live heap by allocating function and
  stack. `--pprofDir` only writes on a clean exit; these dumps survive the
  OOM killer and need no Go toolchain to read.

## [0.3.1] - 2026-09-23

### 🐛 Bug Fixes

- **Volar codegen: warnings printed once** — every codegen worker re-read the
  tsconfig, so vue-tsc warnings such as `[Vue] Resolve plugin path failed`
  (and the `GOLAR_VUE_DEBUG` line) were printed once per worker (5× by
  default). Only the main thread prints them now, like vue-tsc.

## [0.3.0] - 2026-09-23

### ✨ Features

- **Volar codegen by default: same errors as vue-tsc** — the `.vue` virtual
  code now comes from `@vue/language-core`, the codegen vue-tsc runs, taken
  from the project's own `vue-tsc` (so a vue-tsc 2.2 project and a 3.x project
  each get their exact Volar); a bundled copy is used when the project has
  none. Type-checking stays in tsgo. The Go port of the codegen could only
  match one Volar version and lagged behind it: on Pulse ERP (vue-tsc 2.2.12)
  it missed 11 errors vue-tsc reports. The plugin ships in the package
  (`volar/plugin.mjs`), runs in a few Node worker threads sized by the
  launcher's CPU/RAM budget, caches its output in
  `~/.cache/vue-go-tsc/volar-codegen`, reads the checked tsconfig's
  `vueCompilerOptions`, and forwards Volar's per-mapping diagnostic filters.
- **`--codegen=go`** (or `VUE_GO_TSC_CODEGEN=go`) keeps the previous Go
  codegen: fastest, no Node worker.
- **Codegen parity CI** — `scripts/parity-check.mjs` compares vue-tsc, the
  Volar codegen and the Go codegen on `tests/parity` (floating Volar versions,
  nightly run): it fails if the default mode diverges from vue-tsc and warns
  on Go codegen divergences still to port.

### ⚠️ Behavior change

- Projects may see **new errors**: they are the errors vue-tsc already reports
  and the Go codegen missed. `--codegen=go` restores the previous behavior.
- The Volar codegen needs `typescript` in the project (it errors clearly
  otherwise). The editor extension still uses the Go codegen.

### 🐛 Bug Fixes

- A plugin that fails to start or dies mid-run now reports a clear error and
  exits 1 instead of a Go panic, and the Node process exits with tsgo.

## [0.2.4] - 2026-09-23

### 🐛 Bug Fixes

- **Codegen: exported types in a generic `<script setup>`** — leading
  `export interface` / `export type` declarations were left inside the
  generic setup function, where export modifiers are invalid: TS1184
  "Modifiers cannot appear here", cascading errors on every use, and the types
  could not be imported by consumers (TS2614). They are now hoisted above the
  generic wrapper with the imports, like Volar's import section (re-exports,
  `import x = require()` and empty statements too).
- **Codegen: `defineProps<T>()` without a variable in a generic component** —
  its props were typed as `typeof defineProps<T>()`, which stays unresolved
  when `T` depends on the `generic` parameter, so every template access to a
  prop failed (TS2339/TS2551) and parents inferred wrong generic arguments
  (spurious TS2322). The type argument is now extracted into
  `type __VLS_Props = T` bound to `__VLS_props`, as Volar does.
- **Codegen: component `v-model` modifiers** — `v-model.number` (and any
  `v-model:<prop>.<mod>`) now passes `modelModifiers` / `<prop>Modifiers` to
  the component, as Volar does. Components that type their model from the
  modifiers (Nuxt UI's `UInput`: `ApplyModifiers<T, Mod>`) no longer reject a
  number (spurious TS2322). Directive modifiers are now kept in the Vue AST.
- **Diagnostics: unknown props on components are not reported** — unknown
  props are valid in Vue templates (they fall through as attrs), but on
  generic components the generated props object still raised TS2353/TS2561.
  These two codes are now ignored on template prop names, matching Volar's
  default (`checkUnknownProps: false`). Type errors on known props are still
  reported.

## [0.2.3] - 2026-09-23

### 🐛 Bug Fixes

- **CLI: an interrupted install no longer leaves a broken `tsgo` behind** —
  `install.js` wrote the download straight onto `bin/tsgo` and trusted any
  existing file, so an install cut mid-download (Ctrl+C, a sibling
  postinstall failing, a network drop) left a truncated, non-executable binary
  that every later install kept (`spawn … EACCES`). The binary is now
  downloaded to a temporary file, checked against `Content-Length`, and only
  renamed into place once complete; cache copies are atomic; an existing or
  cached binary is kept only if it runs (`--version`), otherwise it is
  replaced. The launcher prints how to repair a missing/broken binary.

## [0.2.2] - 2026-09-23

### 🐛 Bug Fixes

- **CLI: stop pinning the CPU at 100% and share resources between concurrent
  runs** — the `vue-go-tsc` launcher now defaults `GOMAXPROCS` to half of the
  available cores (Go otherwise uses every core). Concurrent runs register in a
  shared instance registry (`$TMPDIR/vue-go-tsc-instances`) and split the
  machine: each new run gets a fair share of the cores and of a 75% RAM pool
  for `GOMEMLIMIT` (so N runs no longer each claim 50% of RAM and thrash the
  GC). The launcher also adapts to other work on the machine: it samples the
  idle cores (~200 ms) and reads the available RAM at startup, and never takes
  more than what is free (at least 1/8 of the cores and 1 GiB, so a momentary
  spike cannot cripple a run). Explicit `GOMAXPROCS` / `GOMEMLIMIT` values are
  always respected.
- **CLI: report a killed `tsgo` as a failure** — a `tsgo` terminated by a
  signal (e.g. the OOM killer) used to make the launcher exit `0`; it now exits
  `128 + signal`. Signals sent to the launcher are forwarded to `tsgo`.

## [0.2.1] - 2026-07-24

### 🐛 Bug Fixes

- **CLI: prevent OOM kills on constrained runners** — the `vue-go-tsc` launcher
  now sets a default `GOMEMLIMIT` (50% of total RAM) before spawning `tsgo`.
  The Go runtime's default GC lets the heap roughly double before collecting,
  which could exceed physical RAM on large Nuxt projects and get the process
  OOM-killed by the kernel (observed ~6.9GB RSS on a 7.7GB self-hosted runner).
  The soft limit keeps the GC aggressive under memory pressure. Override with
  the `GOMEMLIMIT` env var when a project's live heap genuinely needs more.

## [0.2.0] - 2026-07-23

### Added
- **On-disk binary cache** in the npm `postinstall` (`install.js`): the native
  binary is cached under `~/.cache/vue-go-tsc/v<version>/` (override with
  `VUE_GO_TSC_CACHE_DIR`), so CI can restore it across runs and local reinstalls
  skip the download. Cache failures fall back to a direct download and never
  break the install.

### Changed
- **README / docs**: honest, project-dependent performance numbers with real
  benchmarks (Pulse ERP app ~4.7×, its docs site ~18×) and measured error parity
  (4 = 4 on the app, 0 = 0 on docs); the headline is now "~5–25× (project-dependent)".
- `docs/integration.md`: CI binary-cache recipe + monorepo (multi-app) migration guide.



## [0.1.0] - 2025-02-10

### 🎉 Initial Beta Release

First public beta release of vue-tsgo (formerly Golar) — a native Go-based type checker for Vue 3 Single File Components.

### ✨ Features

#### Core Type Checking
- **`<script setup>` support** with full TypeScript integration
- **Template expressions** `{{ }}` with type checking
- **Directives**: `v-if`, `v-else-if`, `v-else`, `v-for`, `v-on`/`@`, `v-bind`/`:`, `v-model`
- **Component type inference** for both imported and globally registered components
- **Dynamic components** `<component :is="expr">` with expression-based resolution
- **Diagnostic mapping** — TypeScript errors mapped to `.vue` source positions

#### Vue 3 Composition API
- ✅ `defineProps` (type-only and runtime with `withDefaults`)
- ✅ `defineEmits` with full emit type inference
- ✅ `defineExpose` for component ref types
- ✅ `defineModel` (Vue 3.4+ two-way binding helper)
- ✅ `defineSlots` with slot type definitions
- ✅ Ref/Computed auto-unwrapping in templates

#### Template Features
- **Event handlers** with proper `$event` typing (simple and compound expressions)
- **Slot props** with type annotations via Volar-compatible codegen
- **Component emit type checking** using normalized event types
- **Element type checking** via `__VLS_asFunctionalElement1`

#### Language Server (LSP)
- **Hover** information for template expressions
- **Go-to-definition** from template to script
- **Completions** for component props, events, slots
- **Diagnostics** with accurate source positions
- **VS Code extension** with syntax highlighting and language features

#### CLI
- **Type checking** via `vue-tsgo -p tsconfig.json --noEmit`
- **Watch mode** for continuous type checking
- **Build mode** (`-b`) for monorepos
- **Multi-platform binaries** (Linux, macOS, Windows, ARM64)

### 🚀 Performance
- **10-50x faster** than vue-tsc (Node.js-based)
- **Lower memory usage** thanks to native Go implementation
- **~98% type checking accuracy** compared to Volar

### 🧪 Testing
- **120+ passing tests** across Vue 3.2, 3.3, 3.4, 3.5, 3.6
- **8 exact match tests** with Volar codegen output
- **Fourslash harness** for language service feature testing

### 📦 Distribution
- **npm package** `vue-tsgo` for global CLI installation
- **VS Code extension** with platform-specific binaries
- **GitHub Releases** with pre-built binaries for all platforms

### 🐛 Known Limitations
- Generic components `<script setup generic="T">` not yet supported
- CSS `v-bind()` in `<style>` blocks not yet supported
- Pug templates `<template lang="pug">` not yet supported
- Some complex template expressions may have inaccurate source mappings

### 🔧 Technical Details
- Built on [typescript-go](https://github.com/microsoft/typescript-go) v5.8
- Codegen architecture inspired by [Volar.js](https://github.com/volarjs/volar.js)
- Go 1.25+ required for building from source
- Zero Node.js dependencies for the CLI binary

---

## [0.0.1] - 2025-01-15

### Internal Alpha Release
- Initial proof-of-concept
- Basic Vue SFC parsing and codegen
- Core directive support (`v-if`, `v-for`)
- TypeScript integration prototype

---

[Unreleased]: https://github.com/aidalinfo/vue-tsgo/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/aidalinfo/vue-tsgo/releases/tag/v0.1.0
[0.0.1]: https://github.com/aidalinfo/vue-tsgo/releases/tag/v0.0.1
