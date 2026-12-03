# Intégration CI — `vue-go-tsc` sur les projets Nuxt (aidalinfo)

Ce guide explique comment brancher **`vue-go-tsc`** (le type-checker Vue natif,
alternative rapide à `vue-tsc`) dans un projet Nuxt de l'org et dans sa CI
GitHub Actions.

> `vue-go-tsc` est la redistribution npm de
> [`NikhilVerma/vue-tsgo`](https://github.com/NikhilVerma/vue-tsgo). Tout le
> mérite technique revient à l'auteur amont ; on ne change que le nom npm et le
> lieu de release.

## Pourquoi

- **~5–25× plus rapide** que `vue-tsc` (Go natif, pas de runtime Node) — le gain
  dépend du projet. Mesuré sur le monorepo **Pulse ERP** : app ~232s → **~49s**
  (~4,7×, projet très *check-bound*), site docs ~28s → **~1,5s** (~18×).
- **Zéro delta d'erreurs sur les fichiers `.vue`** vs `vue-tsc` sur des projets
  réels (vérifié 4 = 4 sur l'app Pulse, 0 = 0 sur les docs). Un léger delta peut
  subsister sur les `.ts/.tsx` (différences amont typescript-go vs tsc) — voir le
  [README](../README.md#error-parity).
- Idéal pour la CI : type-check en quelques secondes au lieu de minutes.

---

## 1. Installation dans le projet

`vue-go-tsc` s'installe comme dev-dependency. Son `postinstall` télécharge le
binaire natif correspondant à la plateforme depuis les
[Releases du fork](https://github.com/aidalinfo/vue-tsgo/releases).

```bash
# Projet mono-app (Nuxt à la racine)
pnpm add -D vue-go-tsc

# Monorepo (app sous app/<name>/, comme irlscript)
pnpm -C app/<name> add -D vue-go-tsc
```

> **Épinglez une version exacte** en CI pour la reproductibilité
> (`"vue-go-tsc": "1.2.3"`, pas `^1.2.3`).

Vérifier l'installation :

```bash
pnpm exec vue-go-tsc --version
```

---

## 2. Script de type-check

Ajoutez un script dans le `package.json` du projet. **Deux modes** selon le
projet — choisissez celui qui correspond.

### Mode A — `nuxt prepare` + tsconfig généré (recommandé par défaut)

Le plus fiable, fonctionne pour Nuxt 3 **et** Nuxt 4, projet simple ou app de
monorepo. Nuxt doit d'abord générer `.nuxt/tsconfig.json`.

```jsonc
{
  "scripts": {
    // remplace / complète `nuxt typecheck`
    "typecheck:vue": "nuxt prepare && vue-go-tsc -p .nuxt/tsconfig.json --noEmit"
  }
}
```

> Nuxt 4 génère plusieurs tsconfig (`.nuxt/tsconfig.app.json`,
> `.nuxt/tsconfig.server.json`, `.nuxt/tsconfig.node.json`). Pointez sur celui
> que votre `nuxt typecheck` utilise (généralement le tsconfig racine qui les
> référence). En cas de doute, utilisez le **Mode B**.

### Mode B — Build mode (`-b`) pour projets composites / monorepos

Pour les gros projets Nuxt avec *project references* (tsconfig composite).
C'est le mode utilisé pour le benchmark 706 fichiers du README.

```jsonc
{
  "scripts": {
    "typecheck:vue": "nuxt prepare && vue-go-tsc -b --noEmit"
  }
}
```

**Prérequis** : un `tsconfig.json` composite correctement configuré (project
references). Si `vue-go-tsc -b` ne trouve rien à checker, c'est que le tsconfig
n'est pas composite → utilisez le Mode A.

### Quel mode choisir ?

| Situation | Mode |
|-----------|------|
| Nuxt standard, une app | **A** |
| Nuxt 4, tsconfig multiples | **A** (pointez le tsconfig racine) |
| Monorepo avec project references | **B** |
| Gros projet, besoin de perf max | **B** |
| Doute / erreurs bizarres avec B | **A** |

---

## 3. Câblage CI (GitHub Actions, self-hosted)

Aligné sur la convention de l'org (cf. `irlscript`) : `runs-on: self-hosted`,
`pnpm/action-setup`, `setup-node` avec cache pnpm. On **ajoute simplement un
step** dans le job CI existant — pas de composite action, pas de reusable
workflow.

### Insertion dans un `ci.yml` existant

```yaml
jobs:
  ci:
    runs-on: self-hosted
    steps:
      - uses: actions/checkout@v4

      - uses: pnpm/action-setup@v4

      - uses: actions/setup-node@v4
        with:
          node-version: 22
          cache: pnpm

      - name: Install dependencies
        run: pnpm install --frozen-lockfile

      # ... vos steps existants (prisma, lint, etc.) ...

      # Type-check Vue/Nuxt avec vue-go-tsc (remplace `nuxt typecheck`)
      - name: Typecheck (vue-go-tsc)
        run: pnpm -C app/<name> typecheck:vue
```

Pour un projet mono-app (Nuxt à la racine), retirez le `-C app/<name>` :

```yaml
      - name: Typecheck (vue-go-tsc)
        run: pnpm typecheck:vue
```

### Exemple complet minimal

```yaml
name: CI

on:
  push:
    branches: [main]
  pull_request:

jobs:
  typecheck:
    runs-on: self-hosted
    steps:
      - uses: actions/checkout@v4
      - uses: pnpm/action-setup@v4
      - uses: actions/setup-node@v4
        with:
          node-version: 22
          cache: pnpm
      - run: pnpm install --frozen-lockfile
      - name: Typecheck (vue-go-tsc)
        run: pnpm -C app/<name> typecheck:vue
```

### Cache du binaire natif en CI

À partir de la **v0.2.0**, le `postinstall` met le binaire téléchargé en cache
sur disque dans `~/.cache/vue-go-tsc/v<version>/` (surchargeable via
`VUE_GO_TSC_CACHE_DIR`). En CI, restaurez ce dossier pour éviter de
re-télécharger le binaire (~27 Mo) à chaque run :

```yaml
      - name: Cache du binaire vue-go-tsc
        uses: actions/cache@v4
        with:
          path: ~/.cache/vue-go-tsc
          key: ${{ runner.os }}-vue-go-tsc-${{ hashFiles('**/pnpm-lock.yaml') }}
          restore-keys: ${{ runner.os }}-vue-go-tsc-

      - name: Install dependencies
        run: pnpm install --frozen-lockfile   # postinstall sert depuis le cache
```

> Placez le step **avant** `pnpm install` : le `postinstall` lit le cache s'il
> est présent, sinon il télécharge puis le peuple pour la fois suivante. Un cache
> froid ou en échec ne casse jamais l'install (repli sur téléchargement direct).

### Monorepo : migrer toutes les apps

Dans un monorepo (plusieurs apps Nuxt), ajoutez `vue-go-tsc` et un script
`typecheck:go` à **chaque** app, puis pilotez-les d'un coup depuis la racine :

```jsonc
// package.json racine
{ "scripts": { "typecheck": "pnpm -r typecheck:go" } }
// chaque app/<name>/package.json
{ "scripts": { "typecheck:go": "nuxt prepare && vue-go-tsc --noEmit -p tsconfig.json" } }
```

En CI, un seul step `pnpm -r typecheck:go` couvre alors toutes les apps.

---

## 4. Migration depuis `vue-tsc` / `nuxt typecheck`

| Avant | Après |
|-------|-------|
| `vue-tsc --noEmit -p tsconfig.json` | `vue-go-tsc -p tsconfig.json --noEmit` |
| `vue-tsc -b --noEmit` | `vue-go-tsc -b --noEmit` |
| `nuxt typecheck` | `nuxt prepare && vue-go-tsc -p .nuxt/tsconfig.json --noEmit` |

**Période de bascule** : `vue-go-tsc` vise le zéro delta sur les `.vue`, mais un
léger delta subsiste sur les `.ts/.tsx` (amont typescript-go vs tsc). Si votre
CI est stricte, gardez temporairement `nuxt typecheck` en parallèle (job
non-bloquant `continue-on-error: true`) le temps de valider la parité sur votre
base, puis retirez-le.

---

## 5. Dépannage

| Symptôme | Cause probable / solution |
|----------|---------------------------|
| `postinstall` échoue au download | Pas d'accès à `github.com/aidalinfo/vue-tsgo/releases` depuis le runner (proxy/réseau). Vérifiez la sortie réseau du self-hosted runner. |
| `Unsupported platform` | Plateforme/arch non couverte (voir `os`/`cpu` du package). Plateformes supportées : linux/darwin/win32 × x64/arm64. |
| `vue-go-tsc: command not found` | Binaire non installé → relancez `pnpm install` ; testez `pnpm exec vue-go-tsc --version`. |
| `-b` ne remonte aucune erreur | tsconfig non composite → utilisez le **Mode A** (`-p .nuxt/tsconfig.json`). |
| Erreurs `.ts` inattendues vs `vue-tsc` | Delta amont typescript-go vs tsc (attendu). Voir la section Error Parity du README. |
| Job `Killed` / exit 137 (OOM killer) | Sur les gros projets, le tas Go de `tsgo` peut dépasser la RAM du runner. Le launcher pose `GOMEMLIMIT` (limite mémoire *soft* du runtime Go) : sous une limite cgroup (conteneur, job de CI, y compris posée sur un cgroup parent), *90 % de cette limite* depuis la **v0.3.2** ; sinon *50 % de la RAM totale*, sans dépasser la RAM libre. Pour forcer : `GOMEMLIMIT=6GiB pnpm typecheck:vue`. Pour savoir ce qui occupe la mémoire d'un run tué : `VUE_GO_TSC_MEMWATCH=./memwatch` écrit un dump texte à chaque Gio franchi (`VUE_GO_TSC_MEMWATCH_STEP=512MiB` pour un pas plus fin), lisible sans Go. |
| CPU à 100 % / plusieurs typechecks en parallèle | Depuis la **v0.2.2**, le launcher pose `GOMAXPROCS` = *moitié des cœurs* par défaut. Les exécutions concurrentes se déclarent dans `$TMPDIR/vue-go-tsc-instances` et se partagent la machine : chaque nouvelle exécution reçoit une part des cœurs et d'un pool de 75 % de la RAM pour `GOMEMLIMIT`. Il tient aussi compte des autres programmes : au démarrage il mesure les cœurs inactifs (~200 ms) et la RAM disponible, et ne prend jamais plus que ce qui est libre (plancher : 1/8 des cœurs et 1 Go). Dans un job de CI (cgroup avec limite mémoire ou quota CPU), il ne mesure plus les cœurs inactifs de l'hôte, qui chutaient à ~0 sur un runner chargé, et borne `GOMAXPROCS` par le quota `cpu.max`. `VUE_GO_TSC_VERBOSE=1` (ou `--extendedDiagnostics`) affiche le budget retenu. Pour forcer : `GOMAXPROCS=4 pnpm typecheck:vue` (on peut aussi réduire `--checkers` / `--builders`). Depuis la **v0.3.8**, pour la mémoire : `GOGC=50` si ni `GOGC` ni `GOMEMLIMIT` ne sont fixés, `--checkers 2` quand le budget mémoire de l'exécution est sous 10 Gio (sauf `--checkers` ou `--singleThreaded` explicite), et 2 workers Volar au plus. Un `GOMEMLIMIT` sous le tas vivant ne réduit pas la mémoire, il ralentit : ne le baisser que comme garde-fou. |
| Nouvelles erreurs après passage en 0.3 | Depuis la **v0.3.0**, le codegen par défaut est celui de Volar (`@vue/language-core` du `vue-tsc` du projet) : vue-go-tsc remonte maintenant **les mêmes erreurs que vue-tsc**, y compris celles que l'ancien codegen Go ne voyait pas (ex. `aria-label` non converti en `ariaLabel` sur un composant qui exige la prop). Ce sont de vraies erreurs vue-tsc : les corriger. En dépannage, l'ancien comportement reste disponible : `vue-go-tsc --codegen=go …` (ou `VUE_GO_TSC_CODEGEN=go`). |
| `Volar codegen: cannot resolve "typescript"` | Le codegen Volar utilise le `typescript` du projet : l'installer en devDependency (`pnpm add -D typescript`), ou utiliser `--codegen=go`. |

---

## Voir aussi

- [README](../README.md) — présentation, perf, parité d'erreurs.
- [Releases du fork](https://github.com/aidalinfo/vue-tsgo/releases) — binaires + versions npm.
- Amont : [NikhilVerma/vue-tsgo](https://github.com/NikhilVerma/vue-tsgo).
