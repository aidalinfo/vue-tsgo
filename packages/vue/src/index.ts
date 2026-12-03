import { createVolarPlugin } from '@golar/volar'
import * as bundledCore from '@vue/language-core'
import bundledCorePkg from '@vue/language-core/package.json' with { type: 'json' }
import { createHash } from 'node:crypto'
import fs from 'node:fs'
import { createRequire } from 'node:module'
import os from 'node:os'
import path from 'node:path'
import process from 'node:process'
import { fileURLToPath } from 'node:url'
import { isMainThread } from 'node:worker_threads'

// Volar codegen mode: the .vue virtual code comes from `@vue/language-core`,
// the same codegen vue-tsc runs, so vue-go-tsc checks exactly what vue-tsc
// checks. Type-checking itself stays in tsgo.
//
// The project's own version is used whenever it has vue-tsc (parity with the
// vue-tsc it would run: 2.2.x and 3.x differ); the bundled copy otherwise.

type LanguageCore = typeof import('@vue/language-core')
type TypeScript = typeof import('typescript')

function fail(message: string): never {
	console.error(`vue-go-tsc: Volar codegen: ${message}\n  (run with --codegen=go to use the built-in Go codegen instead)`)
	process.exit(1)
}

// The tsconfig being checked (set by the vue-go-tsc launcher from -p/--project).
const configPath = path.resolve(process.env.GOLAR_VUE_TSCONFIG ?? 'tsconfig.json')
const projectDir = path.dirname(configPath)

function loadVolar(): { core: LanguageCore, ts: TypeScript, coreVersion: string, source: string } {
	const projectRequire = createRequire(path.join(projectDir, 'package.json'))
	let vueTscRequire: NodeJS.Require | undefined
	let vueTscDir: string | undefined
	try {
		vueTscDir = path.dirname(projectRequire.resolve('vue-tsc/package.json'))
		vueTscRequire = createRequire(path.join(vueTscDir, 'package.json'))
	} catch {
		// no vue-tsc in the project: bundled language-core below
	}

	let ts: TypeScript
	try {
		ts = (vueTscRequire ?? projectRequire)('typescript')
	} catch {
		fail(`cannot resolve "typescript" from ${projectDir}`)
	}

	if (vueTscRequire) {
		try {
			return {
				core: vueTscRequire('@vue/language-core'),
				ts,
				coreVersion: vueTscRequire('@vue/language-core/package.json').version,
				source: vueTscDir!,
			}
		} catch (err) {
			fail(`cannot load @vue/language-core from ${vueTscDir}: ${(err as Error).message}`)
		}
	}
	return { core: bundledCore, ts, coreVersion: bundledCorePkg.version, source: 'bundled' }
}

const { core, ts, coreVersion, source } = loadVolar()

// This module runs in the main thread and again in every codegen worker, each
// reading the tsconfig. Only the main thread may print what that produces
// (e.g. vue-tsc's "[Vue] Resolve plugin path failed" warnings), so it shows
// once, like with vue-tsc, instead of once per worker.
function quietInWorkers<T>(fn: () => T): T {
	if (isMainThread) {
		return fn()
	}
	const saved = { log: console.log, info: console.info, warn: console.warn, error: console.error }
	console.log = console.info = console.warn = console.error = () => {}
	try {
		return fn()
	} finally {
		Object.assign(console, saved)
	}
}

// @vue/language-core 2.x writes the Vue global types to
// node_modules/.vue-global-types/ each time it reads the tsconfig, i.e. once
// per thread (and per recycled codegen worker), while tsgo may be reading that
// file. Rewrite it only when its content changes, and atomically, so tsgo
// never sees it truncated and its mtime stays put between runs.
const configHost: typeof ts.sys = {
	...ts.sys,
	writeFile(fileName, data, writeByteOrderMark) {
		if (ts.sys.readFile(fileName) === data) {
			return
		}
		// ts.sys.writeFile does not create directories: without this, a missing
		// .vue-global-types/ makes language-core fall back to appending the
		// global types to whichever SFC each worker happens to generate first.
		fs.mkdirSync(path.dirname(fileName), { recursive: true })
		const tmp = `${fileName}.${process.pid}.${Math.random().toString(36).slice(2)}.tmp`
		ts.sys.writeFile(tmp, data, writeByteOrderMark)
		fs.renameSync(tmp, fileName)
	},
}

let parsed: ReturnType<LanguageCore['createParsedCommandLine']>
try {
	parsed = quietInWorkers(() =>
		ts.sys.fileExists(configPath)
			? core.createParsedCommandLine(ts, configHost, configPath)
			: core.createParsedCommandLineByJson(ts, configHost, projectDir, {})
	)
} catch (err) {
	fail(`cannot read ${configPath}: ${(err as Error).message}`)
}

if (process.env.GOLAR_VUE_DEBUG && isMainThread) {
	console.error(`[vue-go-tsc] Volar codegen: @vue/language-core ${coreVersion} (${source}), TypeScript ${ts.version}, tsconfig ${configPath}`)
}

const vueLanguagePlugin = quietInWorkers(() => core.createVueLanguagePlugin(ts, parsed.options, parsed.vueOptions, (id: string) => id))

// Root of the checkout: the deepest directory holding both the project and
// the language-core in use. Cache keys are relative to it, so each CI job,
// checked out at its own path, reuses the entries of the previous one.
function cacheRoot(): string {
	if (source === 'bundled') {
		return projectDir
	}
	let root = projectDir
	while (path.relative(root, source).startsWith('..') && path.dirname(root) !== root) {
		root = path.dirname(root)
	}
	return root
}
const root = cacheRoot()

// Everything the generated code depends on besides the .vue file itself,
// including this plugin: it turns Volar's virtual code into the mappings tsgo
// reads, so a fixed plugin must not be served the entries of the previous one.
// Paths under the root (tsconfig options, the vue-tsc directory) are written
// relative to it.
function cacheIdentity(): string | undefined {
	try {
		const plugin = createHash('sha256').update(fs.readFileSync(fileURLToPath(import.meta.url))).digest('hex')
		const identity = JSON.stringify([plugin, coreVersion, source, ts.version, parsed.vueOptions, parsed.options])
		return identity.split(JSON.stringify(root).slice(1, -1)).join('<root>')
	} catch {
		return undefined
	}
}
const identity = process.env.GOLAR_VUE_CACHE === '0' ? undefined : cacheIdentity()

createVolarPlugin({
	filename: fileURLToPath(import.meta.url),
	languagePlugins: [vueLanguagePlugin],
	cache: identity === undefined ? undefined : {
		dir: process.env.GOLAR_VUE_CACHE_DIR ?? path.join(os.homedir(), '.cache', 'vue-go-tsc', 'volar-codegen'),
		key: identity,
		root,
	},
})
