#!/usr/bin/env bash
# Build and install Hamlib 5.0 (pinned commit) with neko-control patches applied.
# Usage:
#   ./scripts/build-hamlib.sh [--prefix /usr/local] [--extra-configure "..."]
set -euo pipefail

HAMLIB_COMMIT="${HAMLIB_COMMIT:-af198ace7697c84f5d8ce084271208e383012792}"
PREFIX="/usr/local"
EXTRA_CONFIGURE=""
SUDO_INSTALL=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --prefix)
      PREFIX="$2"
      shift 2
      ;;
    --extra-configure)
      EXTRA_CONFIGURE="$2"
      shift 2
      ;;
    --sudo)
      SUDO_INSTALL="sudo"
      shift
      ;;
    *)
      echo "Unknown argument: $1" >&2
      exit 1
      ;;
  esac
done

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PATCH_DIR="$(cd "${SCRIPT_DIR}/../patches/hamlib" && pwd)"

WORK_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "${WORK_DIR}"
}
trap cleanup EXIT

TARBALL_URL="https://github.com/Hamlib/Hamlib/archive/${HAMLIB_COMMIT}.tar.gz"
echo "[build-hamlib] Downloading Hamlib ${HAMLIB_COMMIT}..."
curl -fsSL "${TARBALL_URL}" | tar -xz -C "${WORK_DIR}"

SRC_DIR="${WORK_DIR}/Hamlib-${HAMLIB_COMMIT}"
cd "${SRC_DIR}"

shopt -s nullglob
PATCHES=("${PATCH_DIR}"/*.patch)
shopt -u nullglob

for p in "${PATCHES[@]}"; do
  echo "[build-hamlib] Applying patch: $(basename "${p}")"
  patch -p1 --batch --forward < "${p}"
done

echo "[build-hamlib] Bootstrapping..."
./bootstrap

JOBS=4
if command -v nproc >/dev/null 2>&1; then
  JOBS="$(nproc)"
elif command -v sysctl >/dev/null 2>&1; then
  JOBS="$(sysctl -n hw.ncpu)"
fi

echo "[build-hamlib] Configuring (prefix=${PREFIX})..."
# shellcheck disable=SC2086
./configure \
  --prefix="${PREFIX}" \
  --disable-shared \
  --enable-static \
  --without-readline \
  ${EXTRA_CONFIGURE}

echo "[build-hamlib] Building with -j${JOBS}..."
make -j"${JOBS}"

echo "[build-hamlib] Installing..."
${SUDO_INSTALL} make install
if [[ "$(uname -s)" == "Linux" ]] && command -v ldconfig >/dev/null 2>&1; then
  ${SUDO_INSTALL} ldconfig
fi

echo "[build-hamlib] Done."
