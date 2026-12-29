#!/bin/sh
# Fails if tracked files (or the staged diff, with --staged) contain anything
# that looks like a secret or a site identifier. Run before every commit.
#
#   scripts/check-site-info.sh            # scan every tracked file
#   scripts/check-site-info.sh --staged   # scan only what is about to be committed
#
# Allowed vocabulary: documentation addresses (192.0.2/24, 198.51.100/24,
# 203.0.113/24, 2001:db8::/32, link-local fe80::N), MACs 02:00:00:xx:xx:xx / aa:bb:cc:dd:ee:ff,
# MAC masks (contiguous ones then zeros, as an ACL rule's ff:ff:ff:ff:ff:00 --
# a mask, not an address: no device has one),
# serials SSJ0+ of any length (SSJ00000000; a scrub keeps a serial's length), authkeys 0123456789abcdef0123456789abcdef and
# 000...0NN, example.net names, e-mail only at example.com/.net/.org (and
# the commit trailer's noreply@anthropic.com), SSH key comments only as
# key-N (or <comment>/empty). Site-specific words to deny (your domain,
# device names, hostnames) go one per line in local-information/denylist.txt
# (gitignored); the script reads it when present, in a worktree the main
# checkout's.
set -u
top=$(git rev-parse --show-toplevel) && [ -n "$top" ] && cd "$top" || { echo "not in a git repository: nothing was checked" >&2; exit 2; }
# The bytes, whatever the locale: every pattern here is ASCII, and macOS grep
# takes minutes over the whole tree in a UTF-8 one.
LC_ALL=C; export LC_ALL
tmp=$(mktemp) && raw=$(mktemp) || exit 2
trap 'rm -f "$tmp" "$raw"' EXIT
if [ "${1:-}" = "--staged" ]; then
  if git diff --cached --quiet; then echo "nothing is staged: nothing was checked" >&2; exit 2; fi
  git diff --cached --no-color --no-ext-diff --no-textconv -U0 > "$raw" || exit 2
  # Everything before a file's first @@ is its header; after it a + begins an
  # added line, whatever that line holds (one that begins with ++ too).
  sed -n -e '/^diff --git /,/^@@/d' -e 's/^+//p' "$raw" > "$tmp"
  git diff --cached --name-only --diff-filter=ACR >> "$tmp" || exit 2
else
  # Lines alone (-h): a "file:12:" in front would hide what begins a line.
  git grep -h -I -E '.' -- . ':!go.sum' > "$tmp" && [ -s "$tmp" ] || { echo "git grep found no tracked line: nothing was checked" >&2; exit 2; }
  git ls-files >> "$tmp" || exit 2
fi
sort -u -o "$tmp" "$tmp"   # captures repeat themselves: each distinct line once
fail=0
check() { # $1 label; $2 matches (possibly empty)
  if [ -n "$2" ]; then
    echo "!! $1"; printf '%s\n' "$2" | head -n 10 | sed 's/^/   /'; fail=1
  fi
}
harmless_macs() { # MACs on stdin, any spelling: those outside the vocabulary
  sed -E 's/^[^0-9a-fA-F]//; s/[^0-9a-fA-F]$//' | awk '{
      k = tolower($0); gsub(/[^0-9a-f]/, "", k)
      if (k ~ /^020000|^aabbccddeeff$|^00000000000|^0180c2|^01005e|^3333|^02535455|^001122334455$/) next
      if (k ~ /^(ff)*(ff|fe|fc|f8|f0|e0|c0|80|00)(00)*$/) next   # a mask, or all ones
      print
    }' | sort -u
}
check "key material" \
  "$(grep -E 'BEGIN [A-Z ]*PRIVATE KEY|ssh-(rsa|ed25519|dss) AAAA|ecdsa-sha2-nistp[0-9]+ AAAA' "$tmp" | cut -c1-120)"
check "authkey-shaped values that are not a documented dummy" \
  "$(grep -o -i -E '(^|[^0-9a-f])[0-9a-f]{32}([^0-9a-f]|$)' "$tmp" | tr -d -c '0-9a-fA-F\n' | grep -v -i -E '^(0123456789abcdef0123456789abcdef|0{30}[0-9a-f]{2}|ba86f2bbe107c7c57eb5f2690775c712)$' | sort -u)"
# Harmless: 10.6.x is a UniFi Network version number; 10.1.1.1 and 10.1.1.2 are
# test values in SONiC's own sonic-mgmt-common unit tests, carried by a patch
# in contrib/sonic-image/series (not an address of ours).
check "private (RFC 1918) addresses; use 192.0.2.0/24, 198.51.100.0/24 or 203.0.113.0/24" \
  "$(grep -o -E '(^|[^0-9.])(10\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}|192\.168\.[0-9]{1,3}\.[0-9]{1,3}|172\.(1[6-9]|2[0-9]|3[01])\.[0-9]{1,3}\.[0-9]{1,3})([^0-9.]|$)' "$tmp" | tr -d -c '0-9.\n' | grep -v -E '^10\.6\.[0-9]+$|^10\.1\.1\.[12]$' | sort -u)"
# Six pairs with : . - or a blank between them, or Cisco's three groups, after
# anything but another pair; the two halves of the vocabulary are compared
# without the separators.
check "MAC addresses outside the scrub vocabulary (02:00:00:xx:xx:xx, aa:bb:cc:dd:ee:ff)" \
  "$(grep -o -i -E '(^|[^0-9a-f:])(([0-9a-f]{2}[:]){5}[0-9a-f]{2}|([0-9a-f]{2}[.]){5}[0-9a-f]{2}|([0-9a-f]{2}-){5}[0-9a-f]{2}|([0-9a-f]{2} ){5}[0-9a-f]{2}|[0-9a-f]{4}\.[0-9a-f]{4}\.[0-9a-f]{4})([^0-9a-f:]|$)' "$tmp" | harmless_macs)"
# Without separators twelve hex digits are usually a hash or an id: only
# behind a key that says what they are.
check "MAC addresses without separators outside the scrub vocabulary (020000xxxxxx)" \
  "$(grep -o -i -E '(mac|serial|hwaddr|chassis_?id)[a-z_]*["'"'"'\]*[ :=]+["'"'"'\]*[0-9a-f]{12}([^0-9a-z]|$)' "$tmp" | sed -E 's/.*[^0-9a-fA-F]([0-9a-fA-F]{12})[^0-9a-fA-F]?$/\1/' | harmless_macs)"
# udev names a NIC after its MAC (`enx<12 hex>`, an altname in `ip -j link`):
# the same MAC without separators, which the check above cannot see.
check "MAC-derived interface names (enx<mac>) outside the scrub vocabulary" \
  "$(grep -o -i -E 'enx[0-9a-f]{12}' "$tmp" | grep -v -i -E '^enx020000|^enxaabbccddeeff$' | sort -u)"
# IPv6: a link-local or SLAAC address carries the interface's real MAC in
# its EUI-64 half (xxxx:xxff:fexx:xxxx), a global one names the site's
# prefix. Allowed: 2001:db8::/32, fe80::N, fd00::/8 (Docker's default),
# loopback, multicast.
check "IPv6 addresses outside the scrub vocabulary (2001:db8::/32, fe80::N)" \
  "$(grep -o -i -E '(^|[^0-9a-z:.])[0-9a-f]{0,4}(:[0-9a-f]{0,4}){2,7}([^0-9a-z:.]|$)' "$tmp" | sed -E 's/^[^0-9a-fA-F:]//; s/[^0-9a-fA-F:]$//' | grep -i -E '[0-9a-f]{0,2}ff:fe[0-9a-f]{2}:[0-9a-f]{1,4}$|^fe80::[0-9a-f]{1,4}:[0-9a-f]{1,4}|^[23][0-9a-f]{3}:' | grep -v -i -E '^2001:0?db8:' | sort -u)"
# The serial shapes the scrub scripts rewrite: three letters and eight digits
# (EOS, UniFi), two and ten (APC), and lengths between. A placeholder keeps
# the original's length, so SSJ and zeros of any length is allowed.
check "serial numbers (use SSJ and zeros, the serial's length: SSJ00000000)" \
  "$(grep -o -E '(^|[^A-Z0-9])[A-Z]{2,3}[0-9]{8,10}([^A-Z0-9]|$)' "$tmp" | tr -d -c 'A-Z0-9\n' | grep -v -E '^SSJ0+$' | sort -u)"
# E-mail addresses are personal data (an SSH key comment carried an employer
# address into a fixture once): only the documentation domains and the
# commit trailer's address are allowed. The local part starts with a letter
# or digit, so a Python decorator in a diff (`+@click.argument`) is not one.
check "e-mail addresses (use name@example.net)" \
  "$(grep -o -E '[A-Za-z0-9][A-Za-z0-9._%+-]*@[A-Za-z0-9.-]+\.[A-Za-z]{2,}' "$tmp" | grep -v -i -E '@([A-Za-z0-9-]+\.)*example\.(com|net|org)$|^noreply@anthropic\.com$' | sort -u)"
# SSH key comments in controller captures (sshd.auth.key.N.comment=, in
# system_cfg text or inside ndjson strings) name the key's owner or machine:
# scripts/sanitize-controller.py makes them key-N; nothing else is allowed.
check "SSH key comments that are not key-N (scripts/sanitize-controller.py --comments-only <file>)" \
  "$(if [ "${1:-}" = "--staged" ]; then grep -n -E 'sshd\.auth\.key\.[0-9]+\.comment=' "$tmp" | sed 's/^/staged:/'
     else git grep -n -I -E 'sshd\.auth\.key\.[0-9]+\.comment='; fi | awk '{
      s = $0
      while (match(s, /sshd\.auth\.key\.[0-9]+\.comment=[^\\"]*/)) {
        v = substr(s, RSTART, RLENGTH); sub(/^sshd\.auth\.key\.[0-9]+\.comment=/, "", v)
        if (v != "" && v != "<comment>" && v !~ /^key-[0-9]+$/) { split($0, p, ":"); print p[1] ":" p[2] ": comment=" v }
        s = substr(s, RSTART + RLENGTH)
      }
    }' | sort -u)"
# A worktree has no local-information of its own (it is gitignored), so a
# run there reads the main checkout's, found through the shared git
# directory; without this the denylist was skipped silently in a worktree.
deny=local-information/denylist.txt
if [ ! -s "$deny" ]; then
  main=$(cd "$(git rev-parse --git-common-dir)/.." 2>/dev/null && pwd)
  [ -n "$main" ] && [ -s "$main/local-information/denylist.txt" ] && deny="$main/local-information/denylist.txt"
fi
if [ -s "$deny" ]; then
  # Over the tree git's own grep: macOS grep takes minutes with a word list.
  check "site words from local-information/denylist.txt" \
    "$(if [ "${1:-}" = "--staged" ]; then grep -i -F -f "$deny" "$tmp"
       else git grep -n -I -i -F -f "$deny" -- . ':!go.sum'; git ls-files | grep -i -F -f "$deny"; fi | cut -c1-120)"
else
  echo "note: no local-information/denylist.txt here: this site's own words were not looked for"
fi
[ "$fail" -eq 0 ] && echo "ok: no secrets or site identifiers found"
exit $fail
