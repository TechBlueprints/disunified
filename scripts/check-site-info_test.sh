#!/bin/sh
# Tests for scripts/check-site-info.sh's built-in rules, in a throwaway git
# repository (no commits needed: whole-tree mode scans tracked files, and
# --staged the staged diff). The leaking values are assembled at run time so
# this file itself passes the checker.
#
#   scripts/check-site-info_test.sh
set -u
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d) || exit 2
trap 'rm -rf "$work"' EXIT
cd "$work" || exit 2
git init -q .
mkdir scripts
cp "$here/check-site-info.sh" scripts/

fails=0
expect() { # $1 description; $2 wanted exit (0 or 1); $3 text the output must contain; rest: checker args
  desc=$1 want=$2 needle=$3; shift 3
  out=$(scripts/check-site-info.sh "$@" 2>&1); rc=$?
  [ "$rc" -ne 0 ] && rc=1
  if [ "$rc" -ne "$want" ] || ! printf '%s' "$out" | grep -q -F -- "$needle"; then
    echo "FAIL: $desc (exit $rc, want $want; want output containing '$needle')"
    printf '%s\n' "$out" | sed 's/^/    /'
    fails=$((fails + 1))
  else
    echo "ok: $desc"
  fi
}
reset() { git rm -q -r --cached --ignore-unmatch fixture* >/dev/null 2>&1; rm -f fixture*; }

# Clean: documentation addresses, the trailer address, scrubbed comments.
printf 'contact ops@%s or noreply@%s\n' example.net anthropic.com > fixture.md
printf '{"system_cfg": "sshd.auth.key.%s.comment=key-1\\nsshd.auth.key.%s.comment=<comment>\\nsshd.auth.key.%s.comment=\\n"}\n' 1 2 3 > fixture.ndjson
git add fixture.md fixture.ndjson
expect "documentation e-mail and key-N comments pass" 0 "ok: no secrets"
reset

# An e-mail address anywhere else.
dom=corp-mail.org
printf 'owner: someone@%s\n' "$dom" > fixture.md
git add fixture.md
expect "a real-looking e-mail is refused (whole tree)" 1 "someone@$dom"
expect "a real-looking e-mail is refused (--staged)" 1 "someone@$dom" --staged
reset

# A raw SSH key comment, inside an ndjson string and in system_cfg text.
printf '{"system_cfg": "sshd.auth.key.%s.value=<pubkey>\\nsshd.auth.key.%s.comment=%s\\n"}\n' 1 1 builder-laptop > fixture.ndjson
printf 'sshd.auth.key.%s.comment=%s\n' 2 ops-desk > fixture.txt
git add fixture.ndjson fixture.txt
expect "a raw key comment in ndjson is refused, naming file and line" 1 "fixture.ndjson:1: comment=builder-laptop"
expect "a raw key comment in system_cfg text is refused" 1 "fixture.txt:1: comment=ops-desk"
expect "a raw key comment is refused (--staged)" 1 "comment=builder-laptop" --staged
reset

# IPv6: the documentation forms pass; a link-local whose EUI-64 half is a
# MAC, a long-form link-local and a global prefix outside 2001:db8 do not.
printf '{"ipv6": ["%s/64", "%s/64", "%s/80"], "resolved": "%s"}\n' 2001:db8::2 fe80::1 fd00::1 ff02::1 > fixture.json
git add fixture.json
expect "documentation IPv6 forms pass" 0 "ok: no secrets"
reset
eui=$(printf 'fe80::%s:%sff:fe%s:%s' f29f c2 0a d361)   # assembled so this file passes the checker
printf '{"ipv6": ["%s/64"]}\n' "$eui" > fixture.json
git add fixture.json
expect "a MAC-bearing link-local is refused" 1 "$eui"
expect "a MAC-bearing link-local is refused (--staged)" 1 "$eui" --staged
reset
priv=$(printf 'fe80::%s:%s:%s:%s' ff57 1145 7bc6 d70b)
printf '{"dst":"%s","dev":"vmbr0"}\n' "$priv" > fixture.txt
git add fixture.txt
expect "a long-form link-local is refused" 1 "$priv"
reset
glob=$(printf '%s:%s:%s:%s::1' 2605 a601 8068 6800)
printf '{"dst":"%s","dev":"eth0"}\n' "$glob" > fixture.txt
git add fixture.txt
expect "a global IPv6 outside 2001:db8 is refused" 1 "$glob"
reset

# Serials: a scrub keeps a serial's length, so SSJ and zeros of any length
# passes; a real-shaped serial of either family does not.
printf '{"serial": "%s", "chassis": "%s", "card": "%s"}\n' SSJ00000000 SSJ000000000 SSJ0000000000 > fixture.json
git add fixture.json
expect "SSJ0+ placeholders of any length pass" 0 "ok: no secrets"
reset
eos=$(printf '%s%s' JPE 12345678)   # assembled so this file passes the checker
apc=$(printf '%s%s' ZA 1234567890)
printf '{"serial": "%s"}\n' "$eos" > fixture.json
printf 'serial=%s\n' "$apc" > fixture.txt
git add fixture.json fixture.txt
expect "an EOS-shaped serial is refused" 1 "$eos"
expect "an APC-shaped serial is refused" 1 "$apc"
expect "a serial is refused (--staged)" 1 "$apc" --staged
reset
near=$(printf '%s%s' SSJ 00000001)
printf '{"serial": "%s"}\n' "$near" > fixture.json
git add fixture.json
expect "a serial that is SSJ but not all zeros is refused" 1 "$near"
reset

# One made-up address in every spelling, at the start of a line too.
a=5a b=1f c=c2 d=0a e=d3 f=61
for m in "$a:$b:$c:$d:$e:$f" "$a-$b-$c-$d-$e-$f" "$a $b $c $d $e $f" "$a$b.$c$d.$e$f" "8.000.$a:$b:$c:$d:$e:$f" "\"mac\": \"$a$b$c$d$e$f\""; do
  printf '%s\n' "$m" > fixture.txt
  git add fixture.txt
  expect "the MAC spelled '$m' is refused" 1 "$f"
  expect "the MAC spelled '$m' is refused (--staged)" 1 "$f" --staged
  reset
done
printf '02 00 00 00 00 01\n02-00-00-00-00-01\nmac=020000000001\nff-ff-ff-ff-ff-00\n' > fixture.txt
git add fixture.txt
expect "the vocabulary passes in every spelling" 0 "ok: no secrets"
reset

# An added line that begins with ++ is not a diff header.
printf '++ %s\n' "someone@$dom" > fixture.txt
git add fixture.txt
expect "an added line that begins with ++ is read" 1 "someone@$dom" --staged
reset

# No check that could not run says ok.
expect "nothing staged is not a pass" 1 "nothing was checked" --staged
printf "a clean line\n" > fixture.txt; git add fixture.txt
expect "no denylist is said" 0 "denylist.txt here"
(cd / && "$work/scripts/check-site-info.sh") > fixture.out 2>&1; rc=$?
[ "$rc" -eq 2 ] && ! grep -q '^ok' fixture.out && echo "ok: outside a repository it fails" || { echo "FAIL: outside a repository (exit $rc)"; fails=$((fails + 1)); }
rm -f fixture.out

[ "$fails" -eq 0 ] && echo "check-site-info: all rules behave" && exit 0
exit 1
