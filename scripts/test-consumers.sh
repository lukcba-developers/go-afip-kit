#!/usr/bin/env bash
# Compila, analiza y testea proyectos que usan la librería contra ESTA copia
# local, sin modificar sus archivos: usa un go.work temporal con un replace.
# Correrlo antes de publicar una versión.
#
#   scripts/test-consumers.sh <dir con go.mod> [...]
#
# Solo testea los paquetes que dependen de la librería. SKIP_PKGS (regex)
# excluye paquetes, por ejemplo los que necesitan una base de datos. TIMEOUT es
# el límite por paquete.
set -euo pipefail

if (($# == 0)); then
  echo "uso: $0 <dir con go.mod> [...]" >&2
  exit 2
fi

lib="$(cd "$(dirname "$0")/.." && pwd)"
module="$(cd "$lib" && GOWORK=off go list -m)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# local_workspace <dir> <archivo>: crea un go.work con los módulos que hoy usa
# el proyecto (uno, o los de su propio go.work) y la librería reemplazada.
local_workspace() {
  local dir="$1" work="$2" mods
  mods="$(cd "$dir" && go list -m -f '{{.Dir}}')"
  printf '%s\n' "$mods" >"$work.mods"
  (cd "$(dirname "$work")" && GOWORK=off go work init)
  while IFS= read -r mod; do
    GOWORK="$work" go work edit -use="$mod"
  done <"$work.mods"
  GOWORK="$work" go work edit -replace="$module=$lib"
}

# check <dir> <paquetes>: usa el GOWORK del entorno.
check() {
  local dir="$1" pkgs="$2"
  # shellcheck disable=SC2086 # pkgs es una lista separada por espacios
  (cd "$dir" && go build ./... && go vet $pkgs && go test -p 4 -count=1 -timeout "${TIMEOUT:-30m}" $pkgs)
}

# Lo que falló, sin los logs de las apps.
summary() {
  grep -E '^[[:space:]]*--- FAIL|^FAIL|_test\.go:[0-9]+:|\.go:[0-9]+:[0-9]+:|^go: |^panic:' "$1" | head -60 || tail -20 "$1"
}

failed=0
n=0
for dir in "$@"; do
  n=$((n + 1))
  mkdir "$tmp/$n"
  work="$tmp/$n/go.work"
  local_workspace "$dir" "$work"

  pkgs="$(cd "$dir" && GOWORK="$work" go list \
    -f '{{.ImportPath}} {{join .Deps " "}} {{join .TestImports " "}} {{join .XTestImports " "}}' ./... |
    grep -F "$module" | cut -d' ' -f1 | grep -Ev "${SKIP_PKGS:-^$}" | tr '\n' ' ')"

  echo "== $dir"
  if GOWORK="$work" check "$dir" "$pkgs" >"$tmp/$n/local.log" 2>&1; then
    echo "OK    $dir: $(grep -c '^ok' "$tmp/$n/local.log") paquetes con tests"
  elif check "$dir" "$pkgs" >"$tmp/$n/current.log" 2>&1; then
    echo "ROTO  $dir: falla con esta copia y anda con la versión que usa hoy"
    summary "$tmp/$n/local.log"
    failed=1
  else
    echo "FALLA $dir: también falla con la versión que usa hoy. Con esta copia:"
    summary "$tmp/$n/local.log"
    echo "Con la versión que usa hoy:"
    summary "$tmp/$n/current.log"
    failed=1
  fi
done
exit "$failed"
