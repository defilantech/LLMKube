#!/usr/bin/env bash
#
# Regression test for the test-envtest target's -run filter (#2622).
#
# CI's second seed pass runs `make test-envtest`, which runs only the Ginkgo
# controller suite: `-run '^TestControllers$'`. go test exits 0 with "no tests
# to run" when a -run pattern matches nothing, so renaming the suite, or
# splitting it, would turn that pass into a green step that ran no specs.
#
# The rule: the target's recipe carries a -run filter, the filter names
# exactly one test function, and that function exists in internal/controller
# and starts the Ginkgo suite (calls RunSpecs). The self-test runs the check on
# the real tree, then on copies with each failure planted.
#
# Usage: scripts/check-test-envtest-target_test.sh
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# check <root>: prints why and returns 1 when the rule does not hold.
check() {
	local root="$1" recipe pattern name file
	recipe="$(awk '/^test-envtest:/{f=1; next} f && /^\t/{print; next} f{exit}' "$root/Makefile" | grep 'go test' || true)"
	if [[ -z "$recipe" ]]; then
		echo "the test-envtest recipe has no go test line"
		return 1
	fi
	pattern="$(sed -nE "s/.*-run '([^']*)'.*/\1/p" <<<"$recipe")"
	if [[ -z "$pattern" ]]; then
		echo "the test-envtest recipe has no -run '<pattern>' filter, so it runs the whole package"
		return 1
	fi
	# The recipe writes $$ for the shell's $; the pattern must be ^Name$.
	name="$(sed -E 's/^\^//; s/\$+$//' <<<"$pattern")"
	if [[ ! "$name" =~ ^Test[A-Za-z0-9_]+$ ]]; then
		echo "the -run pattern '$pattern' does not name exactly one test function"
		return 1
	fi
	file="$(grep -lE "^func ${name}\(t \*testing\.T\)" "$root"/internal/controller/*_test.go 2>/dev/null || true)"
	if [[ -z "$file" ]]; then
		echo "the -run pattern names $name, which internal/controller does not declare"
		return 1
	fi
	if ! awk -v n="$name" '$0 ~ "^func " n "\\(" {f=1} f && /RunSpecs\(/ {found=1} f && /^}/ {exit} END {exit !found}' "$file"; then
		echo "$name ($file) does not start the Ginkgo suite (no RunSpecs call)"
		return 1
	fi
}

fail=0
expect_pass() {
	local out
	if out="$(check "$1")"; then
		echo "PASS - $2"
	else
		echo "FAIL - $2: $out" >&2
		fail=1
	fi
}
expect_fail() {
	local out
	if out="$(check "$1")"; then
		echo "FAIL - $2: the check passed" >&2
		fail=1
	else
		echo "PASS - $2 ($out)"
	fi
}

expect_pass "$ROOT" "test-envtest runs the Ginkgo controller suite by name"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
plant() {
	rm -rf "${tmp:?}/$1"
	mkdir -p "$tmp/$1/internal/controller"
	cp "$ROOT/Makefile" "$tmp/$1/Makefile"
	cp "$ROOT/internal/controller/suite_test.go" "$tmp/$1/internal/controller/suite_test.go"
}

plant renamed
sed -i.bak 's/^func TestControllers(/func TestControllerSuite(/' "$tmp/renamed/internal/controller/suite_test.go"
expect_fail "$tmp/renamed" "a renamed suite fails"

plant unfiltered
sed -i.bak "/^test-envtest:/,/^\$/ s/ -run '[^']*'//" "$tmp/unfiltered/Makefile"
expect_fail "$tmp/unfiltered" "a recipe without -run fails"

plant widened
sed -i.bak "/^test-envtest:/,/^\$/ s/-run '[^']*'/-run 'TestControllers|TestFetch'/" "$tmp/widened/Makefile"
expect_fail "$tmp/widened" "a pattern naming more than one test fails"

plant notginkgo
sed -i.bak 's/RunSpecs(/runSpecs(/' "$tmp/notginkgo/internal/controller/suite_test.go"
expect_fail "$tmp/notginkgo" "a named test that does not start the suite fails"

exit "$fail"
