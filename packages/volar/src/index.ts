/// <reference types="@volar/typescript" />

import { createPlugin, type Mapping, type ScriptKind } from '@golar/plugin'
import type { LanguagePlugin, VirtualCode } from '@volar/language-core'
import type ts from 'typescript'
import { createHash } from 'node:crypto'
import fs from 'node:fs'
import path from 'node:path'
import { isMainThread } from 'node:worker_threads'

type Promisable<T> = T | Promise<T>

// Files a worker generates before it is replaced, when the language plugin
// cannot release them. Bounds the leak to ~150 MiB per worker for the cost
// of a worker start-up every 500 files (each start-up reloads TypeScript,
// @vue/language-core and the tsconfig).
const WORKER_MAX_TASKS_WITHOUT_DISPOSE = 500

// Cache entries unused for this long are deleted when a run starts. A hit
// refreshes the entry's mtime (at most once a day), so the entries of the
// files a project still has stay; those of old file contents go away, and a
// cache kept between CI jobs does not grow forever.
const CACHE_MAX_AGE_MS = 14 * 24 * 60 * 60 * 1000
const CACHE_TOUCH_MS = 24 * 60 * 60 * 1000

// Every diagnostic code a `@vue/language-core` `verification.shouldReport`
// filters (2.2.x and 3.x): unknown props (2353/2561), unused locals (6133),
// unknown ctx properties (2339/2551). Bit i of a mapping's suppression mask
// stands for SHOULD_REPORT_CODES[i]; the Go host uses the same table.
const SHOULD_REPORT_CODES = [2339, 2353, 2551, 2561, 6133]

function suppressionMask(verification: unknown): number {
	if (typeof verification !== 'object' || verification === null) {
		return 0
	}
	const shouldReport = (verification as { shouldReport?: (source: string | undefined, code: string | number) => boolean }).shouldReport
	if (typeof shouldReport !== 'function') {
		return 0
	}
	let mask = 0
	for (const [bit, code] of SHOULD_REPORT_CODES.entries()) {
		if (!shouldReport(undefined, code)) {
			mask |= 1 << bit
		}
	}
	return mask
}

export type CreateVolarPluginOptions = {
	filename: string
	languagePlugins: LanguagePlugin<string>[]
	// On-disk cache of generated service code. `key` must identify everything
	// the codegen output depends on besides the file (Volar version, options).
	// File names are keyed relative to `root`, so a checkout at another path
	// (each CI job has its own) reuses the cache; an output that mentions
	// `root` is not cached.
	cache?: { dir: string, key: string, root: string } | undefined
}

type ServiceCodeResult = Awaited<ReturnType<Parameters<typeof createPlugin>[0]['createServiceCode']>>

function readCache(file: string): ServiceCodeResult | undefined {
	try {
		const result = JSON.parse(fs.readFileSync(file, 'utf8'))
		const now = Date.now()
		if (now - fs.statSync(file).mtimeMs > CACHE_TOUCH_MS) {
			fs.utimesSync(file, now / 1000, now / 1000)
		}
		return result
	} catch {
		return undefined
	}
}

function writeCache(file: string, result: ServiceCodeResult, root: string) {
	try {
		const json = JSON.stringify(result)
		if (json.includes(JSON.stringify(root).slice(1, -1))) {
			return
		}
		fs.mkdirSync(path.dirname(file), { recursive: true })
		const tmp = `${file}.${process.pid}.${Math.random().toString(36).slice(2)}.tmp`
		fs.writeFileSync(tmp, json)
		fs.renameSync(tmp, file)
	} catch {
		// the cache is an optimization only
	}
}

// Delete the entries unused for CACHE_MAX_AGE_MS, and temporary files left
// by an interrupted run. In the background: the run never waits for it.
async function pruneCache(dir: string) {
	const now = Date.now()
	try {
		for (const name of await fs.promises.readdir(dir)) {
			const file = path.join(dir, name)
			try {
				const { mtimeMs } = await fs.promises.stat(file)
				if (now - mtimeMs > (name.endsWith('.tmp') ? CACHE_TOUCH_MS : CACHE_MAX_AGE_MS)) {
					await fs.promises.unlink(file)
				}
			} catch {
				// removed meanwhile by a concurrent run
			}
		}
	} catch {
		// no cache yet
	}
}

export function createVolarPlugin(opts: CreateVolarPluginOptions) {
	if (opts.cache && isMainThread) {
		void pruneCache(opts.cache.dir)
	}
	createPlugin({
		filename: opts.filename,
		extraExtensions: opts.languagePlugins.flatMap(p => p.typescript?.extraFileExtensions?.map(e => `.${e.extension}`) ?? []),
		// A language plugin without disposeVirtualCode keeps every file it
		// generated (@vue/language-core before 3.x: ~0.3 MiB per SFC, in a
		// registry private to the module): recycle the worker instead.
		maxTasksPerWorker: opts.languagePlugins.every(p => p.disposeVirtualCode != null) ? undefined : WORKER_MAX_TASKS_WITHOUT_DISPOSE,
		async createServiceCode(fileName, sourceText) {
			const cacheFile = opts.cache
				? path.join(opts.cache.dir, createHash('sha256').update(opts.cache.key).update('\0').update(path.relative(opts.cache.root, fileName)).update('\0').update(sourceText).digest('hex') + '.json')
				: undefined
			if (cacheFile) {
				const cached = readCache(cacheFile)
				if (cached) {
					return cached
				}
			}
			const result = generate(fileName, sourceText)
			if (cacheFile) {
				writeCache(cacheFile, result, opts.cache!.root)
			}
			return result
		},
	})

	function generate(fileName: string, sourceText: string): ServiceCodeResult {
			for (const plugin of opts.languagePlugins) {
				if (plugin.createVirtualCode == null) {
					continue
				}
				const languageId = plugin.getLanguageId(fileName)
				if (languageId == null) {
					continue
				}

				const virtualCode = plugin.createVirtualCode(fileName, languageId, {
					getLength() {
						return sourceText.length
					},
					getText(start, end) {
					  return sourceText.slice(start, end)
					},
					dispose() {},
					getChangeRange() {
						return undefined
					},
				}, {
					getAssociatedScript(scriptId) {
						return undefined
					},
				})
				if (virtualCode == null) {
					continue
				}
				try {
					return toServiceCode(plugin, virtualCode, sourceText)
				} finally {
					// Each file is generated once and handed to tsgo: the language
					// plugin must not keep it (@vue/language-core keeps every virtual
					// code in a registry until it is disposed: ~0.35 MiB per SFC).
					plugin.disposeVirtualCode?.(fileName, virtualCode)
				}
			}
			throw new Error('Unknown language')
	}

	function toServiceCode(plugin: LanguagePlugin<string>, virtualCode: VirtualCode, sourceText: string): ServiceCodeResult {
				const serviceScript = plugin.typescript!.getServiceScript(virtualCode)
				const serviceText = serviceScript!.code.snapshot.getText(0, serviceScript!.code.snapshot.getLength())

				const verificationMappings = serviceScript!.code.mappings.filter(m => m.data.verification)
				const sourceOffsets = new Set<number>()
				const serviceOffsets = new Set<number>()

				for (const m of verificationMappings) {
					for (const [i, offset] of m.sourceOffsets.entries()) {
						sourceOffsets.add(offset)
						sourceOffsets.add(offset + m.lengths[i]!)
					}
					for (const [i, offset] of m.generatedOffsets.entries()) {
						serviceOffsets.add(offset)
						serviceOffsets.add(offset + (m.generatedLengths ?? m.lengths)[i]!)
					}
				}

				const sourceOffsetsUtf8 = new Map<number, number>()
				const serviceOffsetsUtf8 = new Map<number, number>()

				let currentUtf8Pos = 0
				const sortedSourceOffsets = Array.from(sourceOffsets).sort((a, b) => a - b)
				for (const [i, offset] of sortedSourceOffsets.entries()) {
					sourceOffsetsUtf8.set(offset, currentUtf8Pos += Buffer.byteLength(sourceText.slice(sortedSourceOffsets[i-1] ?? 0, offset)))
				}
				currentUtf8Pos = 0
				const sortedServiceOffsets = Array.from(serviceOffsets).sort((a, b) => a - b)
				for (const [i, offset] of sortedServiceOffsets.entries()) {
					serviceOffsetsUtf8.set(offset, currentUtf8Pos += Buffer.byteLength(serviceText.slice(sortedServiceOffsets[i-1] ?? 0, offset)))
				}

				// One suppression mask and one group id per emitted mapping, in the
				// same order. A Volar mapping with several offsets (`__combineToken`)
				// is emitted as one mapping per offset, all with its group id.
				const mappingSuppressedCodes: number[] = []
				const mappingGroups: number[] = []
				const mappings = verificationMappings
					.flatMap((m, group): Mapping[] => {
						const mask = suppressionMask(m.data.verification)
						for (let i = 0; i < m.sourceOffsets.length; i++) {
							mappingSuppressedCodes.push(mask)
							mappingGroups.push(group)
						}
						return m.sourceOffsets.map((sourceOffset, i) => {
							const generatedOffset = m.generatedOffsets[i]!
							const sourceLength = m.lengths[i]!
							const generatedLength = m.generatedLengths?.[i] ?? sourceLength

							const sourceOffsetUtf8 = sourceOffsetsUtf8.get(sourceOffset)!
							const generatedOffsetUtf8 = serviceOffsetsUtf8.get(generatedOffset)!
							// `satisfies`: a misspelt `serviceLength` made the plugin host fall
							// back to the source length.
							return {
								sourceOffset: sourceOffsetUtf8,
								serviceOffset: generatedOffsetUtf8,
								sourceLength: sourceOffsetsUtf8.get(sourceOffset + sourceLength)! - sourceOffsetUtf8,
								serviceLength: serviceOffsetsUtf8.get(generatedOffset + generatedLength)! - generatedOffsetUtf8,
							} satisfies Mapping
						})
					})

				// No ignore ranges: like vue-tsc's transformDiagnostic, a diagnostic is
				// dropped only when its start or end does not map back through these
				// verification mappings, which the host already does. Masking the
				// service ranges no mapping covers also dropped errors that map through
				// zero-length boundary points (`__combineToken`: `v-model` checked as
				// `modelValue`, camelized props…).
				return {
					serviceText,
					scriptKind: tsScriptKindToGolar(serviceScript?.scriptKind),
					mappings,
					mappingSuppressedCodes,
					mappingGroups,
				}
	}
}

function tsScriptKindToGolar(scriptKind: ts.ScriptKind | undefined): ScriptKind {
	switch (scriptKind) {
		case 1 satisfies ts.ScriptKind.JS:
			return 'js'
		case 2 satisfies ts.ScriptKind.JSX:
			return 'jsx'
		case 3 satisfies ts.ScriptKind.TS:
			return 'ts'
		case 4 satisfies ts.ScriptKind.TSX:
			return 'tsx'
		default:
			return 'ts'
	}
}
