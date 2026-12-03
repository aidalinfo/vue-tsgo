# vue-go-tsc en CI : RAM et CPU par job (étude, décembre 2026)

Question posée : comment faire consommer beaucoup moins de RAM et de CPU à
vue-go-tsc par job Sève, et faut-il réécrire en Rust ?

## En bref

- **Pas de réécriture en Rust.** La mémoire et le CPU sont dans le parseur, le
  binder et le vérificateur de typescript-go (tsgo), pas dans le code propre à
  Golar. Réécrire Golar ne gagnerait rien ; réécrire le vérificateur TypeScript
  est hors de portée (§ 4).
- **Ce qui marche, mesuré sur Pulse ERP** (même job, même machine) :
  `--codegen=go` −26 % de durée et −1 Gio de RSS ; `--checkers 2` −33 % de
  durée pour +850 Mio (§ 3).
- **Le mode incrémental marche depuis la 0.3.4** : un run à chaud du projet
  `app` de pulse-erp passe de 13,5 s à **2,5 s** (Check time 11,1 s →
  0,026 s, § 5). Avant, le programme changeait d'un run à l'autre : ce
  n'était pas le code Vue généré, mais le dédoublonnage des copies pnpm de
  vue-router par tsgo (peers non triés dans le Package ID). Reste à garder le
  `.tsbuildinfo` d'un job Sève à l'autre.
- **Lanceur corrigé** pour les jobs qui ne fixent pas `GOMAXPROCS` (§ 2).
- **Fuite du codegen Volar corrigée** (§ 3) : le worker Node gardait chaque
  SFC généré (≈ 0,3 Mio par fichier). Avec `@vue/language-core` 3.x, chaque
  fichier est libéré (`disposeVirtualCode`) ; avec la 2.x (vue-tsc 2.2.12,
  comme Pulse ERP), qui ne sait pas libérer un fichier, le worker est remplacé
  tous les 500 fichiers. **Mesuré sur le job réel de pulse-erp : pic mémoire
  du job −949 Mio (6 345 → 5 397 Mio, −15 %), pic de Node −631 Mio (−46 %),
  même durée** (§ 3).

## 1. Sources

- **Kubernetes `par-eco` (Loki, Prometheus)** : les runners Sève
  (`vm-seve-worker-01/02`, `seve-scw1-0x`, `desktop-pulsemyit`, `fedora`,
  `soulhost`…) sont **hors du cluster**. Loki ne reçoit que les journaux de
  `seve-api` (attributions de jobs, mises à l'écart de runners) et Prometheus ne
  scrape que le cluster : aucune métrique de RSS ni de CPU par job.
- **API Sève** (`seve ci view --json`) : seule la durée de chaque unité
  (`durationMs`). À demander côté Sève : enregistrer `memory.peak` et
  `cpu.stat` du cgroup de chaque unité ; sans cela, chaque mesure demande un
  run dédié.
- **Runs dédiés** : tâche `t_mx6m0r249eig` de projet-erp-crm-v2 (2/12/2026),
  vue-go-tsc 0.3.2, projet `app` de pulse-erp, dans l'environnement de l'étape
  CI (`GOMAXPROCS=4`, `GOLAR_PLUGIN_WORKERS=1`, `GOMEMLIMIT=6GiB`,
  `--singleThreaded`), cache Volar froid. Mesures lues dans `/proc` toutes les
  0,5 s (RSS de l'arbre de processus, VmHWM de tsgo, temps CPU), `gctrace`,
  `--extendedDiagnostics` et un dump `VUE_GO_TSC_MEMWATCH`.

## 2. Pourquoi la durée varie d'un runner à l'autre

Durées de l'unité `Typecheck (vue-go-tsc)` de pulse-erp, 25 derniers runs :
26–41 s sur soulhost et desktop-pulsemyit, 97–135 s sur vm-seve-worker-01/02.

Mesuré (variante `--singleThreaded`) :

| runner | elapsed | CPU tsgo | Parse | Check | GC (part du CPU) |
|---|---|---|---|---|---|
| desktop-pulsemyit (i9-13900K) | 29 s | 30 s | 8,9 s | 15,3 s | 4 % |
| max-framework (i7-1370P, chargé) | 94 s | 96 s | 34,2 s | 50,7 s | 2 % |
| fedora (4 cœurs, 2 jobs) | tué à 674 s | — | — | — | un marquage de 456 s |

- **Le run est presque mono-cœur** : durée ≈ CPU de tsgo. La vérification
  n'utilise qu'un vérificateur, et le parse attend le codegen Volar, qui n'a
  qu'un worker Node dans cette CI.
- **Le GC n'est pas en cause sur une machine saine** : 23 à 25 cycles, 2 à 4 %
  du CPU, tas vivant ≈ 4 Gio sous `GOMEMLIMIT=6GiB`.
- **L'écart vient donc de la vitesse des cœurs** (×3,3 à ×3,8 sur Parse et
  Check). Confirmé pour les vm-seve-worker (relevé de l'agent d'infra, en
  lecture seule, 2/12/2026) : les deux VM tournent sur **un AMD EPYC 7281**
  (Zen 1, 2017) partagé, sur l'hyperviseur `sd-148476` qui fait tourner
  40 vCPU pour 32 threads. VM100 (`vm-seve-worker-01`, 8 vCPU en mode `host`,
  20 Gio) ; VM101 (`vm-seve-worker-02`, 4 vCPU avec le modèle générique
  `x86-64-v2-AES`, 12 Gio, sans swap, 8 Gio de budget pour ses 2 slots). Pour un
  run presque mono-cœur, plus de vCPU n'aide pas : il faut moins de travail
  par job ou des cœurs plus rapides.
- **fedora (Framework i7-1360P) : un conteneur trop petit pour ses slots.**
  Relevé par le RMM (lecture seule) : le daemon tourne dans le conteneur
  Docker `seve-node`, limité à **9 Gio sans swap** et **4,5 CPU**, avec
  `SEVE_SLOTS=4` et `SEVE_JOB_MEMORY_MB=0` (pas de plafond par job). Son
  cgroup a atteint sa limite (`memory.peak` = `memory.max`) et compte
  1 869 714 événements `max` : le noyau y récupère de la mémoire en
  permanence, ce qui explique le marquage du GC de 456 s. Les kills sont des
  OOM de ce cgroup parent (`CONSTRAINT_MEMCG`, `oom_memcg=…docker-….scope`),
  pas du cgroup du job : 6 le 2/12/2026, dont tsgo à 5,1 et 6,0 Gio et un Node
  à 5,1 Gio. Un typecheck Nuxt de 5 à 6 Gio ne tient pas à côté d'un autre
  job dans 9 Gio partagés entre 4 slots. À régler sur le runner (moins de
  slots, plus de mémoire pour le conteneur ou un plafond par job), pas dans
  vue-go-tsc.

### Le lanceur, quand le job ne fixe pas `GOMAXPROCS`

La CI de projet-erp-crm-v2 fixe `GOMAXPROCS=4` et `GOLAR_PLUGIN_WORKERS=1` :
elle n'est pas concernée. Mais sans ces variables, le lanceur calculait
`GOMAXPROCS` à partir des cœurs **inactifs de toute la machine** (`/proc/stat`
sur 200 ms). Dans un job Sève (`j_mx6n04lp09wy` : cgroup `memory.max = 8 Gio`,
`cpu.max = 10 cœurs`, machine de 12 cœurs à charge 12), cet échantillon vaut
≈ 0 : `GOMAXPROCS=1` et un seul worker de codegen.

**Corrigé** : dans un cgroup limité (mémoire ou quota CPU), le lanceur ne
mesure plus l'inactivité de l'hôte (le noyau partage déjà les cœurs entre les
cgroups des jobs) et borne `GOMAXPROCS` par le quota `cpu.max`, que le runtime
Go respecte pour sa valeur par défaut mais que le lanceur écrasait. Dans le job
ci-dessus : `GOMAXPROCS=5` et 2 workers. Sur un poste de développeur (pas de
limite), l'échantillon est conservé.

Le lanceur affiche son budget avec `--diagnostics`, `--extendedDiagnostics` ou
`VUE_GO_TSC_VERBOSE=1`. Relevé tel quel dans un job Sève sur
desktop-pulsemyit, peu chargé : l'échantillon d'inactivité y valait 14,4
cœurs et l'ancien calcul donnait le même `GOMAXPROCS=7`. La différence
n'apparaît que sur un runner chargé, comme dans le job `j_mx6n04lp09wy`.

```
vue-go-tsc: GOMAXPROCS=7, GOMEMLIMIT=18.9 GiB, codegen=go, from 15 cores, 1 run(s), RAM 21.0 GiB (13.9 GiB available), cgroup limit 21.0 GiB
```

## 3. Où vont la mémoire et le CPU

`--extendedDiagnostics` sur pulse-erp : **5 968 fichiers, 3,0 millions de
lignes**, 6,0 M de symboles, 1,67 M de types, 7,0 M d'instanciations, 4,07 Go
utilisés.

Tas vivant (dump memwatch à 4 Gio, 3,5 Gio vivants) :

| part | quoi |
|---|---|
| 56 % | `core.Pool` : nœuds AST du parseur et symboles du binder et du vérificateur |
| ≈ 25 % | vérificateur : propriétés d'unions et d'intersections, types objet, tables de symboles instanciées, relations |
| 4 % | contenu des fichiers lus (`os.ReadFile` via `golar.helperFS`) |
| 1 % | code de service Vue (`pluginhost.CreateServiceCode`) |

L'essentiel de la mémoire est donc proportionnel à la **taille du programme**
(3 M de lignes, surtout des `.d.ts` de Nuxt et des dépendances), pas au code
de Golar. Le RSS total de l'arbre (6,25 Gio) dépasse celui de tsgo (4,9 Gio)
de ≈ 1,3 Gio : c'est Node, pour le codegen Volar.

**Une partie de cette mémoire Node est une fuite.** `@vue/language-core`
range chaque code virtuel dans un registre privé au module. La 3.x permet de
l'en retirer (`disposeVirtualCode`), que le plugin n'appelait pas ; la 2.x
(vue-tsc 2.2.12, celle de Pulse ERP) n'offre aucun moyen de le faire. Banc
d'essai (plugin seul, 1 worker, SFC synthétiques de `tests/parity`) :

| version | SFC | avant | après |
|---|---|---|---|
| vue-tsc 3.x | 1 000 / 2 000 / 4 000 | 704 / 1 061 / 1 751 Mio | 460 / 500 / 480 Mio (`disposeVirtualCode`) |
| vue-tsc 2.2.12 | 2 000 | ≈ 1 000 Mio | ≈ 585 Mio (worker remplacé tous les 500 fichiers, +0,5 à 1 s) |

La croissance était linéaire et un tas plafonné à 256 Mio faisait tomber le
worker : c'était bien de la rétention, pas des déchets en attente du GC.

**Correction d'une première version de cette étude** : elle annonçait
≈ 0,5 Gio de moins sur le job pulse-erp avec le seul `disposeVirtualCode`. La
mesure réelle (tâche `t_mx6ps5sjodyb`, 4 runs alternés sur un même runner) n'a
montré aucun gain : pic de l'arbre 6 228 à 6 474 Mio dans les deux cas, dans le
bruit. La raison : ERP utilise le `@vue/language-core` 2.2.12 de son vue-tsc,
qui n'a pas `disposeVirtualCode`, et l'appel optionnel ne faisait rien. D'où
le remplacement périodique du worker pour la 2.x.

**Mesure réelle après correction** (tâche `t_mx6r5i0asma7`, vue-go-tsc à
`eefb612`, typecheck `app` de pulse-erp dans les réglages de la CI, runs
alternés OLD/NEW/OLD/NEW sur un même runner Ryzen 5 3600) :

| | ancien plugin (0.3.2) | nouveau | écart |
|---|---|---|---|
| pic de l'arbre (tsgo + Node) | 6 402 / 6 288 Mio | 5 392 / 5 401 Mio | **−949 Mio (−15 %)** |
| pic de Node | 1 379 / 1 375 Mio | 748 / 744 Mio | **−631 Mio (−46 %)** |
| VmHWM de tsgo | 5 043 / 4 933 Mio | 4 942 / 4 948 Mio | inchangé |
| durée | 40,2 / 43,7 s | 40,1 / 44,2 s | inchangée |
| CPU de Node | 20 / 21 s | 23 / 25 s | +3,5 s (redémarrages du worker) |
| erreurs TS | 0 | 0 | identiques |

Le job de typecheck d'ERP tient donc sous 5,5 Gio au lieu de 6,4 Gio, ce qui
laisse la marge pour `--checkers 2` (+850 Mio, −33 % de durée) sous les 8 Gio
du job.

### Variantes mesurées (desktop-pulsemyit, même job)

| variante | RSS arbre | VmHWM tsgo | durée | CPU tsgo + Node | erreurs |
|---|---|---|---|---|---|
| A `--singleThreaded` (CI actuelle) | 6 253 Mio | 4 882 Mio | 29,2 s | 30 + 12 s | 0 |
| B `--checkers 2` | 7 128 Mio | 5 731 Mio | 19,5 s | 39 + 12 s | 0 |
| C `--singleThreaded --codegen=go` | **5 202 Mio** | 5 142 Mio | **21,5 s** | 31 + 0 s | 0 |
| D `--incremental`, froid | 6 460 Mio | 5 088 Mio | 28,1 s | 33 + 12 s | 0 |
| D `--incremental`, chaud | 6 958 Mio | 5 592 Mio | 54,3 s | 52 + 19 s | 0 |

- **C** : plus de Node, −1 Gio de RSS, −26 % de durée, −12 s de CPU. Le parse
  passe de 8,9 s à 3,0 s. Même résultat (0 erreur) sur ce commit, mais cela ne
  prouve pas la parité quand il y a des erreurs : le codegen Go manquait 11
  erreurs de vue-tsc en 0.3.0. La parité se juge avec
  `scripts/parity-check.mjs`.
- **B** : −33 % de durée pour +850 Mio. L'arbre monte à 7,0 Gio, trop près des
  8 Gio du job tant que Node est là ; B + C tiendrait mieux.
- **D chaud ne gagne rien** : il revérifie tout. Le nombre de lignes du
  programme change d'un run Volar à l'autre (2 998 257, 2 998 246, 2 998 336,
  3 004 852) : le code virtuel n'est apparemment pas déterministe, ce qui
  invalide le `.tsbuildinfo` (le run chaud a aussi coïncidé avec un peu de
  pression mémoire). Premier suspect : `node_modules/.vue-global-types/`, que
  `@vue/language-core` réécrit à chaque passe (la CI d'ERP le déclare déjà
  comme fichier produit). Vérification à faire : comparer ces `.d.ts` entre
  deux runs ; s'ils sont identiques, comparer le code de service d'un même SFC
  (`go run ./cmd/test_codegen <fichier.vue> --service` ne couvre que le
  codegen Go, il faut donc le dump du plugin Volar).

## 4. Faut-il réécrire en Rust ?

**Non, pas Golar.** Golar (parseur SFC, mapping, glue) représente une part
négligeable du tas et du CPU (§ 3). Une réécriture en Rust coûterait des mois
et la parité avec vue-tsc, pour un gain à peu près nul.

Réimplémenter **le vérificateur** soi-même est hors de portée : c'est tout
TypeScript. L'écosystème Rust ne le fait pas non plus en partant de zéro :
Oxlint fait ses règles avec types **sur tsgo** (tsgolint) ; Ezno et tsz restent
expérimentaux.

**À surveiller : tsrs** (`oxc-project/tsrs`), un portage **en Rust de tsgo
lui-même**, annoncé par Cloudflare. Chiffres annoncés, non vérifiés ici :
jusqu'à 8× plus rapide et environ 70 % de mémoire en moins que TypeScript 7.0
à nombre de vérificateurs égal ; parité « sur des milliers de baselines »
contre TypeScript 7.1 bêta, avec des écarts connus documentés. Comme tsrs suit
la structure de tsgo, Golar pourrait y être **porté** (le patch
`patches/0001-Golar-extension.patch` et les shims) plutôt que réécrit : c'est
la seule voie Rust qui ait du sens. À évaluer quand tsrs exposera un hôte de
compilation équivalent (fichiers virtuels, ajustement des diagnostics) et aura
une version stable. D'ici là, remonter le sous-module vers TypeScript 7.1
apporte les optimisations du checker Go sans rien changer à Golar.

## 5. Incrémental : cause de la variance et mesure après correction

Le diagnostic sur pulse-erp (tâches `t_mx79z7y9c9d3`, `t_mx7ac8kmocsn`,
`t_mx7ay87vuib4`) a montré que :

- le code Vue généré est identique octet pour octet d'un run à l'autre ;
- le projet sans `.vue` (`.nuxt/tsconfig.server.json`) est stable ;
- sur le projet `app`, même avec `--codegen=go`, des `.d.ts` de vue-router
  entrent ou sortent du programme. La résolution est identique ; c'est le
  **Package ID** qui varie : tsgo y suffixe les peers du paquet
  (`5.2.0+vue@3.5.43+vite@8.2.4+…`) dans l'ordre d'une map Go. Les copies pnpm
  qui ont les mêmes peers fusionnaient donc tantôt, tantôt non. Comme
  vue-router augmente le module `vue` (portée globale), chaque variation
  faisait revérifier tout le programme.

Correctif (0.3.4) : les peers sont triés, comme l'a déjà fait l'upstream
typescript-go (`internal/module/resolver.go`, test
`TestPackageIdPeerDependenciesAreSorted`).

Mesure avec la 0.3.4 (job `j_mx7dzohopn80`, `--checkers 2 --codegen=go`,
`GOMAXPROCS=4 GOLAR_PLUGIN_WORKERS=1 GOMEMLIMIT=6GiB`) :

| | Files | Lines | Check | Total |
|---|---|---|---|---|
| run 1 | 5 980 | 2 983 862 | 10,98 s | 13,16 s |
| run 2 | 5 980 | 2 983 862 | 11,44 s | 13,70 s |
| `--incremental`, froid | 5 980 | 2 983 862 | 11,08 s | 13,47 s |
| `--incremental`, chaud | 5 980 | 2 983 862 | **0,026 s** | **2,49 s** |

`--explainFiles` donne la même liste de fichiers vue-router sur 3 runs. Pour
en profiter en CI, le job de typecheck doit retrouver le `.tsbuildinfo` du run
précédent : à prévoir côté projet (fichier produit déclaré ou cache Sève), en
gardant le run complet sur la branche principale.

## 6. Leviers, par rapport gain / effort

| # | Levier | Effet mesuré ou attendu | Où |
|---|---|---|---|
| 1 | **Fait** : lanceur sans échantillon d'inactivité dans un cgroup, quota `cpu.max` appliqué | jobs sans `GOMAXPROCS` fixé : plus de run mono-cœur sur un runner chargé | lanceur |
| 2 | **Fait (0.3.4)** : programme déterministe ; reste à garder le `.tsbuildinfo` entre jobs | run à chaud 13,5 → 2,5 s sur pulse-erp (mesuré) | CI du projet / Sève |
| 3 | `--codegen=go` dans la CI, une fois la parité vérifiée sur les cas d'erreur | −1 Gio de RSS, −26 % de durée (mesuré) | `internal/vue/codegen` + CI |
| 4 | `--checkers 2` : tient désormais sous 8 Gio avec le codegen recyclé (≈ 6,25 Gio attendus) | −33 % de durée, +850 Mio (mesuré) | CI du projet |
| 5 | Remonter typescript-go (TypeScript 7.1) | gains du checker Go, sans code Golar | sous-module + patch |
| 6 | Réduire ce que le vérificateur garde en double (dans la veine de 0.3.2), guidé par memwatch | quelques % de tas par correctif | patch typescript-go |
| 7 | Ne pas lancer deux programmes (`shared` puis `app`) si `app` inclut déjà `shared/**` | un passage complet en moins | CI de projet-erp-crm-v2 |
| 8 | Sève : `memory.peak` et temps CPU par unité dans l'API | décisions mesurées sans run dédié | dépôt seve |
| 9 | fedora : 9 Gio sans swap pour 4 slots sans plafond par job (§ 2) → moins de slots ou plus de mémoire | supprimer les OOM du conteneur | runner fedora |

Les scripts de mesure sont dans le snapshot de la tâche `t_mx6m0r249eig`
(`app/pulse/.measure/all.sh`, `VARIANTS="A C"` pour en limiter les variantes).
