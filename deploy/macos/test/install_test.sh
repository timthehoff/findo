#!/bin/bash
# Tests for deploy/macos/install.sh. It runs the real installer, on any machine
# with bash, against shims for the macOS and network bits (uname, brew,
# launchctl, curl, Postgres, Caddy, findo-server), in a throwaway HOME. Checks
# what it writes (Caddyfile, launchd plists, .env), what it refuses to do, and
# that a secret never ends up anywhere but caddy.env.
#
#   deploy/macos/test/install_test.sh
set -u

HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
INSTALL=$HERE/../install.sh
FAILS=0
TESTS=0

fail() { echo "  FAIL: $*"; FAILS=$((FAILS + 1)); }
contains() { grep -qF -- "$2" "$1" 2>/dev/null; }
has() { contains "$1" "$2" || fail "$1 should contain: $2"; }
hasnt() { contains "$1" "$2" && fail "$1 should not contain: $2"; }
mode() { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }

# ---- a fresh fake machine for each test ----
setup() {
  W=$(mktemp -d)
  HOME_DIR=$W/home
  DATA=$HOME_DIR/Library/Application\ Support/Findo
  BIN=$HOME_DIR/.local/bin
  AGENTS=$HOME_DIR/Library/LaunchAgents
  CALLS=$W/calls.log
  mkdir -p "$HOME_DIR" "$W/bin" "$W/pg/bin" "$W/brew/bin" "$W/llama/bin" "$W/stubs"
  : > "$CALLS"
  echo 0 > "$W/users"

  # macOS and its tools. (The single quotes are deliberate: $1 belongs to the shim.)
  # shellcheck disable=SC2016
  printf '#!/bin/sh\ncase "$1" in -m) echo arm64;; *) echo Darwin;; esac\n' > "$W/bin/uname"
  printf '#!/bin/sh\nexit 0\n' > "$W/bin/plutil"
  printf '#!/bin/sh\nexit 0\n' > "$W/bin/sleep"
  printf '#!/bin/sh\necho 192.168.1.50\n' > "$W/bin/ipconfig"
  cat > "$W/bin/launchctl" <<SH
#!/bin/sh
echo "launchctl \$*" >> "$CALLS"
[ "\$1" = print ] && exit 1
exit 0
SH
  cat > "$W/bin/brew" <<SH
#!/bin/sh
echo "brew \$*" >> "$CALLS"
case "\$1" in
  --prefix)
    case "\${2:-}" in
      "") echo "$W/brew" ;;
      llama.cpp) echo "$W/llama" ;;
      *) echo "$W/pg" ;;
    esac ;;
  list) grep -qx "\$3" "$W/installed" 2>/dev/null && exit 0 || exit 1 ;;
  install) echo "\$2" >> "$W/installed"; [ "\$2" = caddy ] && cp "$W/stubs/caddy" "$W/brew/bin/caddy" ;;
esac
exit 0
SH
  # Postgres
  printf '#!/bin/sh\nexit 0\n' > "$W/pg/bin/pg_isready"
  printf '#!/bin/sh\nexit 0\n' > "$W/pg/bin/createdb"
  cat > "$W/pg/bin/psql" <<SH
#!/bin/sh
echo "psql \$*" >> "$CALLS"
case "\$*" in
  *pg_database*) echo 1 ;;
  *"CREATE EXTENSION"*)
    if [ -n "\${STUB_NO_VECTOR:-}" ]; then echo 'ERROR: extension "vector" is not available' >&2; exit 1; fi ;;
  *"count(*) FROM users"*) cat "$W/users" ;;
esac
SH
  # llama.cpp's server, and a shasum that knows the pinned hash belongs to the
  # fake model file (real hashing can't make a stand-in match a real model's)
  cat > "$W/llama/bin/llama-server" <<SH
#!/bin/sh
[ -n "\${STUB_LLAMA_BROKEN:-}" ] && exit 1
exit 0
SH
  PIN=$(sed -n 's/^MODEL_SHA256=//p' "$INSTALL")
  cat > "$W/bin/shasum" <<SH
#!/bin/sh
for f; do :; done
if grep -q '^FAKEMODEL' "\$f" 2>/dev/null; then h=$PIN; else h=0000000000000000000000000000000000000000000000000000000000000000; fi
echo "\$h  \$f"
SH
  # Caddy and Findo themselves
  cat > "$W/stubs/caddy" <<SH
#!/bin/sh
echo "caddy \$*" >> "$CALLS"
case "\$1" in
  list-modules) [ -n "\${STUB_NO_CF:-}" ] || echo dns.providers.cloudflare; echo http ;;
  validate)
    if [ -n "\${STUB_VALIDATE_FAIL:-}" ]; then
      # the real Cloudflare plugin echoes a malformed token into its error
      [ -n "\${STUB_ECHO:-}" ] && echo "{\\"msg\\":\\"provision dns.providers.cloudflare: API token '\$STUB_ECHO' appears invalid\\"}" >&2
      echo "Error: adapting config: bad" >&2; exit 1
    fi
    # what a running Caddy leaves behind for a private CA
    d="\$XDG_DATA_HOME/caddy/pki/authorities/local"; mkdir -p "\$d"; echo ROOTCERT > "\$d/root.crt" ;;
esac
exit 0
SH
  cat > "$W/stubs/findo-server" <<SH
#!/bin/sh
echo "findo-server \$* (in \$(pwd))" >> "$CALLS"
if [ "\$1 \$2" = "user add" ]; then echo "Created admin."; echo "  https://stub/enroll#TOKEN123"; fi
exit 0
SH
  cat > "$W/bin/curl" <<SH
#!/bin/sh
echo "curl \$*" >> "$CALLS"
out=; url=
while [ \$# -gt 0 ]; do
  case "\$1" in -o) out=\$2; shift ;; http*) url=\$1 ;; esac
  shift
done
case "\$url" in
  */healthz | */health) exit 0 ;;
  *huggingface.co/*)
    [ -n "\${STUB_MODEL_FAIL:-}" ] && exit 22
    if [ -n "\${STUB_BAD_MODEL:-}" ]; then echo garbage > "\$out"; else echo FAKEMODEL > "\$out"; fi ;;
  *caddyserver.com/api/download*)
    [ -n "\${STUB_DL_FAIL:-}" ] && exit 22
    cp "$W/stubs/caddy" "\$out" ;;
  *) exit 22 ;;
esac
SH
  chmod +x "$W"/bin/* "$W"/pg/bin/* "$W"/llama/bin/* "$W"/stubs/*
}

# run [VAR=value ...]: the installer on the fake machine; output in $OUT, status in $RC.
run() {
  OUT=$W/out
  env -i PATH="$W/bin:/usr/bin:/bin" HOME="$HOME_DIR" LC_ALL=C TMPDIR="$W" \
    FINDO_BINARY="$W/stubs/findo-server" FINDO_TTY=/nonexistent "$@" \
    sh "$INSTALL" > "$OUT" 2>&1
  RC=$?
}
ran_ok() { [ "$RC" = 0 ] || { fail "installer exited $RC"; sed 's/^/    | /' "$OUT"; }; }
ran_bad() { [ "$RC" != 0 ] || fail "installer should have failed"; }
cleanup() { rm -rf "$W"; }

t() { TESTS=$((TESTS + 1)); echo "- $1"; setup; "$1"; cleanup; }

# ---- tests ----

no_https_without_a_terminal_keeps_findo_local() {
  run
  ran_ok
  [ -f "$DATA/Caddyfile" ] && fail "no Caddyfile without HTTPS"
  [ -f "$AGENTS/com.findo.caddy.plist" ] && fail "no Caddy agent without HTTPS"
  [ -f "$AGENTS/com.findo.server.plist" ] || fail "Findo's own agent is always installed"
  has "$DATA/.env" FINDO_MASTER_KEY=
  hasnt "$DATA/.env" FINDO_PUBLIC_URL
  has "$OUT" "FINDO_HTTPS=public"
  [ "$(grep -c 'launchctl bootstrap' "$CALLS")" = 2 ] || fail "only Findo's and the model service's agents should be started"
  has "$OUT" "user add --admin <name>"
}

private_ca_sets_up_caddy_and_explains_trust() {
  run FINDO_HTTPS=private FINDO_HOST=Findo.Home.Arpa
  ran_ok
  has "$DATA/Caddyfile" "findo.home.arpa {"
  has "$DATA/Caddyfile" "tls internal"
  has "$DATA/Caddyfile" "admin off"
  has "$DATA/Caddyfile" "reverse_proxy 127.0.0.1:8080"
  hasnt "$DATA/Caddyfile" dns
  has "$DATA/.env" "FINDO_PUBLIC_URL=https://findo.home.arpa"
  has "$CALLS" "brew install caddy"
  [ -f "$DATA/caddy.env" ] && fail "a private CA needs no secrets file"
  P=$AGENTS/com.findo.caddy.plist
  has "$P" "<string>$W/brew/bin/caddy</string>"
  has "$P" "<string>--adapter</string>"
  has "$P" "<string>$DATA/Caddyfile</string>"
  hasnt "$P" "--envfile"
  has "$P" "<key>XDG_DATA_HOME</key>"
  has "$P" "<string>$DATA/caddy-data</string>"
  has "$CALLS" "caddy validate --config $DATA/Caddyfile"
  [ "$(mode "$DATA/Caddyfile")" = 600 ] || fail "Caddyfile mode"
  # trusting the certificate authority
  [ -f "$DATA/findo-root-ca.crt" ] || fail "the root certificate should be copied somewhere easy to AirDrop"
  has "$OUT" "security add-trusted-cert"
  has "$OUT" "Certificate Trust Settings"
  has "$OUT" "root.key"
  # DNS reminder with the LAN address
  has "$OUT" "192.168.1.50"
  has "$OUT" "findo.home.arpa"
  has "$CALLS" "--resolve findo.home.arpa:443:127.0.0.1"
  has "$CALLS" "-k " # a private certificate can't be checked yet
}

public_mode_downloads_caddy_and_keeps_the_token_in_one_file() {
  tok=cfTOKEN_abc-123XYZ
  run FINDO_HTTPS=public FINDO_HOST=findo.example.com FINDO_DNS_TOKEN=$tok
  ran_ok
  has "$CALLS" "os=darwin&arch=arm64&p=github.com/caddy-dns/cloudflare"
  [ -x "$BIN/findo-caddy" ] || fail "the Cloudflare-enabled Caddy should be installed"
  hasnt "$CALLS" "brew install caddy"
  has "$DATA/Caddyfile" "findo.example.com {"
  has "$DATA/Caddyfile" "dns cloudflare {env.CLOUDFLARE_API_TOKEN}"
  hasnt "$DATA/Caddyfile" "tls internal"
  has "$DATA/caddy.env" "CLOUDFLARE_API_TOKEN=$tok"
  [ "$(mode "$DATA/caddy.env")" = 600 ] || fail "caddy.env must be private (mode $(mode "$DATA/caddy.env"))"
  P=$AGENTS/com.findo.caddy.plist
  has "$P" "<string>--envfile</string>"
  has "$P" "<string>$DATA/caddy.env</string>"
  has "$CALLS" "--envfile $DATA/caddy.env"
  # the secret lives only in caddy.env
  for f in "$DATA/Caddyfile" "$P" "$AGENTS/com.findo.server.plist" "$DATA/.env" "$OUT" "$CALLS"; do hasnt "$f" "$tok"; done
  hasnt "$CALLS" "-k " # a public certificate is checked properly
  has "$DATA/.env" "FINDO_PUBLIC_URL=https://findo.example.com"
}

public_mode_needs_a_token_and_changes_nothing_without_one() {
  run FINDO_HTTPS=public FINDO_HOST=findo.example.com
  ran_bad
  has "$OUT" FINDO_DNS_TOKEN
  [ -e "$BIN/findo-server" ] && fail "nothing should be installed before the questions are settled"
  run FINDO_HTTPS=public FINDO_HOST=findo.example.com 'FINDO_DNS_TOKEN=bad token!'
  ran_bad
  has "$OUT" "doesn't look like a Cloudflare API token"
}

bad_host_names_are_refused_before_anything_is_changed() {
  for h in http://findo.example.com findo.example.com:8443 192.168.1.5 findo -bad.example.com a..b.example.com findo.example.com. 'find o.example.com' ''; do
    run FINDO_HTTPS=private "FINDO_HOST=$h"
    ran_bad
    if [ -n "$h" ]; then has "$OUT" "isn't a usable host name"; else has "$OUT" "FINDO_HOST is required"; fi
    [ -e "$BIN/findo-server" ] && fail "'$h' was refused but things were installed"
  done
  run FINDO_HTTPS=sideways FINDO_HOST=findo.example.com
  ran_bad
  has "$OUT" "FINDO_HTTPS must be"
}

questions_are_asked_on_the_terminal() {
  printf '2\nfindo.home.arpa\nalice\n' > "$W/answers"
  run FINDO_TTY="$W/answers"
  ran_ok
  has "$OUT" "How should Findo get a certificate?"
  has "$DATA/Caddyfile" "findo.home.arpa {"
  has "$DATA/Caddyfile" "tls internal"
  has "$CALLS" "findo-server user add --admin alice (in $DATA)"
  has "$OUT" "https://stub/enroll#TOKEN123"

  cleanup; setup
  printf '1\nFindo.Example.com\ntermTOKEN987\n\n' > "$W/answers"
  run FINDO_TTY="$W/answers"
  ran_ok
  has "$DATA/Caddyfile" "findo.example.com {"
  has "$DATA/caddy.env" "CLOUDFLARE_API_TOKEN=termTOKEN987"
  hasnt "$OUT" "termTOKEN987"
  hasnt "$CALLS" "user add" # a blank name means "later"
  has "$OUT" "user add --admin <name>"

  cleanup; setup
  printf '3\n\n' > "$W/answers"
  run FINDO_TTY="$W/answers"
  ran_ok
  [ -f "$DATA/Caddyfile" ] && fail "choosing to skip must not set up Caddy"
}

a_rerun_updates_without_touching_the_setup() {
  run FINDO_HTTPS=private FINDO_HOST=findo.home.arpa
  ran_ok
  key=$(grep '^FINDO_MASTER_KEY=' "$DATA/.env")
  echo "# hand-edited" >> "$DATA/Caddyfile"
  : > "$CALLS"
  run # no answers, no variables: it's an update
  ran_ok
  has "$DATA/Caddyfile" "# hand-edited"
  has "$DATA/.env" "$key"
  has "$DATA/.env" "FINDO_PUBLIC_URL=https://findo.home.arpa"
  has "$OUT" "https://findo.home.arpa/"
  has "$CALLS" "launchctl bootstrap"
  [ "$(grep -c 'launchctl bootstrap' "$CALLS")" = 3 ] || fail "all three agents should be restarted on an update"
  [ "$(grep -c '^FINDO_PUBLIC_URL=' "$DATA/.env")" = 1 ] || fail "FINDO_PUBLIC_URL should appear once"
}

a_public_rerun_refreshes_caddy_and_keeps_the_token() {
  run FINDO_HTTPS=public FINDO_HOST=findo.example.com FINDO_DNS_TOKEN=keepMe123
  ran_ok
  : > "$CALLS"
  run
  ran_ok
  has "$CALLS" "os=darwin&arch=arm64&p=github.com/caddy-dns/cloudflare"
  has "$DATA/caddy.env" "CLOUDFLARE_API_TOKEN=keepMe123"
  has "$CALLS" "--envfile $DATA/caddy.env"

  # a failed refresh keeps the Caddy that's there
  : > "$CALLS"
  run STUB_DL_FAIL=1
  ran_ok
  has "$OUT" "keeping the one already installed"
  [ -x "$BIN/findo-caddy" ] || fail "the existing Caddy was lost"
  # ...but there's nothing to keep on a fresh machine
  cleanup; setup
  run STUB_DL_FAIL=1 FINDO_HTTPS=public FINDO_HOST=findo.example.com FINDO_DNS_TOKEN=x1
  ran_bad
  has "$OUT" "could not download Caddy"
}

changing_the_host_name_needs_a_deliberate_yes() {
  run FINDO_HTTPS=private FINDO_HOST=one.home.arpa
  ran_ok
  run FINDO_HTTPS=private FINDO_HOST=two.home.arpa
  ran_bad
  has "$OUT" "enroll again"
  has "$OUT" FINDO_CHANGE_HOST=1
  has "$DATA/.env" "FINDO_PUBLIC_URL=https://one.home.arpa"
  has "$DATA/Caddyfile" "one.home.arpa {"
  run FINDO_HTTPS=private FINDO_HOST=two.home.arpa FINDO_CHANGE_HOST=1
  ran_ok
  has "$DATA/.env" "FINDO_PUBLIC_URL=https://two.home.arpa"
  has "$DATA/Caddyfile" "two.home.arpa {"
  hasnt "$DATA/Caddyfile" "one.home.arpa"
  # saying the same host again is not a change
  run FINDO_HTTPS=private FINDO_HOST=two.home.arpa
  ran_ok
}

a_caddyfile_caddy_rejects_stops_the_install() {
  run FINDO_HTTPS=private FINDO_HOST=findo.home.arpa STUB_VALIDATE_FAIL=1
  ran_bad
  has "$OUT" "rejected the generated"
  has "$OUT" "adapting config"
  hasnt "$CALLS" "launchctl bootstrap"
}

a_rejected_token_is_not_echoed_back() {
  tok=wrongTOKEN_abc-123XYZ_0123456789abcd
  run FINDO_HTTPS=public FINDO_HOST=findo.example.com FINDO_DNS_TOKEN=$tok STUB_VALIDATE_FAIL=1 STUB_ECHO=$tok
  ran_bad
  hasnt "$OUT" "$tok"
  has "$OUT" "[token hidden]"
  has "$OUT" "appears invalid" # the rest of Caddy's message is still shown
  has "$OUT" "rejected the generated"
  # the saved token would be reused, so say how to give a new one
  has "$OUT" "FINDO_DNS_TOKEN=<your token>"

  # the same when the token comes from an earlier run's caddy.env
  cleanup; setup
  run FINDO_HTTPS=public FINDO_HOST=findo.example.com FINDO_DNS_TOKEN=$tok
  ran_ok
  run STUB_VALIDATE_FAIL=1 STUB_ECHO=$tok
  ran_bad
  hasnt "$OUT" "$tok"
  has "$OUT" "[token hidden]"

  # a hand-edited token with characters that can't go in a pattern: its lines are dropped
  cleanup; setup
  run FINDO_HTTPS=public FINDO_HOST=findo.example.com FINDO_DNS_TOKEN=$tok
  odd='a.b*c/d'
  printf 'CLOUDFLARE_API_TOKEN=%s\n' "$odd" > "$DATA/caddy.env"
  run STUB_VALIDATE_FAIL=1 "STUB_ECHO=$odd"
  ran_bad
  hasnt "$OUT" "$odd"
  has "$OUT" "lines that mention the API token were hidden"
  has "$OUT" "adapting config" # lines without it still show

  # a private authority has no token and no hint about one
  cleanup; setup
  run FINDO_HTTPS=private FINDO_HOST=findo.home.arpa STUB_VALIDATE_FAIL=1
  ran_bad
  hasnt "$OUT" FINDO_DNS_TOKEN
}

a_caddy_without_the_cloudflare_plugin_is_refused() {
  run FINDO_HTTPS=public FINDO_HOST=findo.example.com FINDO_DNS_TOKEN=abc STUB_NO_CF=1
  ran_bad
  has "$OUT" "Cloudflare DNS plugin"
}

the_first_administrator_is_only_offered_when_there_are_no_accounts() {
  run FINDO_ADMIN=bob
  ran_ok
  has "$CALLS" "findo-server user add --admin bob (in $DATA)"

  cleanup; setup
  echo 3 > "$W/users"
  run FINDO_ADMIN=bob
  ran_ok
  hasnt "$CALLS" "user add"
  has "$OUT" "Users page"

  cleanup; setup
  run 'FINDO_ADMIN=bad name!'
  ran_bad
  has "$OUT" "isn't a usable name"
}

widening_http_addr_is_called_out() {
  mkdir -p "$DATA"
  printf 'FINDO_MASTER_KEY=abc\nHTTP_ADDR=:8080\n' > "$DATA/.env"
  run FINDO_HTTPS=private FINDO_HOST=findo.home.arpa
  ran_ok
  has "$OUT" "also serves plain HTTP"
  has "$DATA/Caddyfile" "reverse_proxy 127.0.0.1:8080"
  has "$DATA/.env" FINDO_MASTER_KEY=abc # an existing .env is edited, never replaced
}

a_custom_findo_port_is_proxied() {
  mkdir -p "$DATA"
  printf 'FINDO_MASTER_KEY=abc\nHTTP_ADDR=127.0.0.1:9090\n' > "$DATA/.env"
  run FINDO_HTTPS=private FINDO_HOST=findo.home.arpa
  ran_ok
  has "$DATA/Caddyfile" "reverse_proxy 127.0.0.1:9090"
  has "$CALLS" "http://127.0.0.1:9090/healthz"
}

# Sourcing this file (INSTALL_TEST_SOURCE_ONLY=1) gives setup/run without running the tests.
[ "${INSTALL_TEST_SOURCE_ONLY:-}" = 1 ] && return 0 2>/dev/null

pgvector_is_installed_and_checked_before_findo_starts() {
  run
  ran_ok
  has "$CALLS" "brew install pgvector"
  has "$CALLS" "CREATE EXTENSION IF NOT EXISTS vector"
  # A rerun on a machine that has it installs nothing again.
  run
  ran_ok
  [ "$(grep -c 'brew install pgvector' "$CALLS")" = 1 ] || fail "pgvector installed twice"
}

a_postgres_without_pgvector_stops_the_install() {
  run STUB_NO_VECTOR=1
  ran_bad
  has "$OUT" "cannot load pgvector"
  [ -f "$AGENTS/com.findo.server.plist" ] && fail "no agent should be written when the database can't be used"
}

embed_model_service_is_installed_and_bound_to_this_machine() {
  run
  ran_ok
  has "$CALLS" "brew install llama.cpp"
  has "$CALLS" "huggingface.co/CompendiumLabs/bge-base-en-v1.5-gguf/resolve/24914efd"
  has "$DATA/models/bge-base-en-v1.5-q8_0.gguf" FAKEMODEL
  P=$AGENTS/com.findo.embed.plist
  has "$P" "<string>$W/llama/bin/llama-server</string>"
  has "$P" "<string>--embeddings</string>"
  has "$P" "<string>--host</string>"
  has "$P" "<string>127.0.0.1</string>"
  has "$P" "<string>8081</string>"
  has "$P" "<string>$DATA/models/bge-base-en-v1.5-q8_0.gguf</string>"
  has "$P" "embed.log"
  hasnt "$P" "0.0.0.0"
  hasnt "$P" DYLD
  [ "$(grep -c 'launchctl bootstrap' "$CALLS")" = 2 ] || fail "Findo's and the model service's agents should both be started"
}

a_rerun_keeps_the_model_without_downloading_it_again() {
  run
  ran_ok
  run
  ran_ok
  [ "$(grep -c 'curl .*huggingface.co' "$CALLS")" = 1 ] || fail "the model was downloaded more than once"
  [ "$(grep -c 'brew install llama.cpp' "$CALLS")" = 1 ] || fail "llama.cpp installed twice"
  [ -f "$AGENTS/com.findo.embed.plist" ] || fail "the model service's agent should still be there"
}

a_corrupt_model_on_disk_is_replaced() {
  mkdir -p "$DATA/models"
  echo half-a-download > "$DATA/models/bge-base-en-v1.5-q8_0.gguf"
  run
  ran_ok
  has "$DATA/models/bge-base-en-v1.5-q8_0.gguf" FAKEMODEL
}

a_download_with_the_wrong_checksum_is_not_installed() {
  run STUB_BAD_MODEL=1
  ran_bad
  has "$OUT" "checksum doesn't match"
  [ -f "$DATA/models/bge-base-en-v1.5-q8_0.gguf" ] && fail "a model that fails its checksum must not be left in place"
  [ -f "$AGENTS/com.findo.embed.plist" ] && fail "no model service without a verified model"
  [ -f "$AGENTS/com.findo.server.plist" ] && fail "nothing should be started after a failed install"
}

a_failed_model_download_stops_the_install() {
  run STUB_MODEL_FAIL=1
  ran_bad
  has "$OUT" "could not download the embedding model"
  [ -f "$AGENTS/com.findo.server.plist" ] && fail "nothing should be started after a failed install"
}

an_offline_install_uses_the_model_you_supply() {
  echo FAKEMODEL > "$W/mine.gguf"
  run FINDO_MODEL="$W/mine.gguf"
  ran_ok
  hasnt "$CALLS" "huggingface.co"
  has "$DATA/models/bge-base-en-v1.5-q8_0.gguf" FAKEMODEL
}

a_model_you_supply_is_checked_too() {
  echo not-the-model > "$W/mine.gguf"
  run FINDO_MODEL="$W/mine.gguf"
  ran_bad
  has "$OUT" "checksum doesn't match"
  [ -f "$DATA/models/bge-base-en-v1.5-q8_0.gguf" ] && fail "an unverified model must not be installed"
}

the_model_service_can_be_skipped() {
  run FINDO_EMBED=0
  ran_ok
  hasnt "$CALLS" "llama.cpp"
  hasnt "$CALLS" "huggingface.co"
  [ -d "$DATA/models" ] && fail "no model directory when the model service is skipped"
  [ -f "$AGENTS/com.findo.embed.plist" ] && fail "no model agent when the model service is skipped"
  [ "$(grep -c 'launchctl bootstrap' "$CALLS")" = 1 ] || fail "only Findo's agent should be started"
}

a_llama_server_that_will_not_start_stops_the_install() {
  run STUB_LLAMA_BROKEN=1
  ran_bad
  has "$OUT" "llama-server won't start"
  has "$OUT" "DYLD_LIBRARY_PATH"
  [ -f "$AGENTS/com.findo.server.plist" ] && fail "nothing should be started after a failed install"
}

for fn in no_https_without_a_terminal_keeps_findo_local \
  private_ca_sets_up_caddy_and_explains_trust \
  public_mode_downloads_caddy_and_keeps_the_token_in_one_file \
  public_mode_needs_a_token_and_changes_nothing_without_one \
  bad_host_names_are_refused_before_anything_is_changed \
  questions_are_asked_on_the_terminal \
  a_rerun_updates_without_touching_the_setup \
  a_public_rerun_refreshes_caddy_and_keeps_the_token \
  changing_the_host_name_needs_a_deliberate_yes \
  a_caddyfile_caddy_rejects_stops_the_install \
  a_rejected_token_is_not_echoed_back \
  a_caddy_without_the_cloudflare_plugin_is_refused \
  the_first_administrator_is_only_offered_when_there_are_no_accounts \
  widening_http_addr_is_called_out \
  a_custom_findo_port_is_proxied \
  pgvector_is_installed_and_checked_before_findo_starts \
  a_postgres_without_pgvector_stops_the_install \
  embed_model_service_is_installed_and_bound_to_this_machine \
  a_rerun_keeps_the_model_without_downloading_it_again \
  a_corrupt_model_on_disk_is_replaced \
  a_download_with_the_wrong_checksum_is_not_installed \
  a_failed_model_download_stops_the_install \
  an_offline_install_uses_the_model_you_supply \
  a_model_you_supply_is_checked_too \
  the_model_service_can_be_skipped \
  a_llama_server_that_will_not_start_stops_the_install; do
  t "$fn"
done

echo
if [ "$FAILS" = 0 ]; then echo "all $TESTS install tests passed"; else echo "$FAILS failure(s) in $TESTS tests"; exit 1; fi
