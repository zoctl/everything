#!/bin/sh
# Checks everything's hand-written gRPC and Remote Execution API messages
# against grpc-go and the stubs generated from the API's .proto files,
# both ways and over TLS. It needs the network once, for this module's
# dependencies, which stay out of everything's own go.mod.
#
#   make interop
set -u
cd "$(dirname "$0")"
EV=${EV:-$PWD/../bin/everything}
[ -x "$EV" ] || { echo "no $EV: make build first, or set EV"; exit 1; }
T=$(mktemp -d)
PIDS=
cleanup() {
	kill $PIDS 2>/dev/null
	wait 2>/dev/null
	chmod -R u+w "$T" 2>/dev/null
	rm -rf "$T"
}
trap cleanup EXIT
# INTEROP is this module built already, for a machine without Go.
I=${INTEROP:-$T/interop}
[ -n "${INTEROP:-}" ] || go build -o "$I" . || exit 1
case $(uname -s) in Darwin) OS=macos ;; *) OS=linux ;; esac
fail=0
want() { # name, text, output
	if printf '%s' "$3" | grep -qF -- "$2"; then
		echo "ok   $1"
	else
		echo "FAIL $1: wanted \"$2\" in:"
		printf '%s\n' "$3" | tail -8
		fail=1
	fi
}

echo "=== grpc-go client against everything serve and a worker"
EVERYTHING_REMOTE_TOKEN=tok "$EV" serve -listen 127.0.0.1:18981 -dir "$T/server" > "$T/serve.log" 2>&1 &
PIDS="$PIDS $!"
sleep 1
EVERYTHING_REMOTE_TOKEN=tok "$EV" worker -dir "$T/worker" -j 2 grpc://127.0.0.1:18981 > "$T/worker.log" 2>&1 &
PIDS="$PIDS $!"
sleep 1
want "without the token: Unauthenticated" "Unauthenticated" "$("$I" client 127.0.0.1:18981 2>&1)"
TOKEN=tok OSFAMILY=$OS "$I" client 127.0.0.1:18981 || fail=1

echo "=== everything build against a grpc-go server"
mkdir -p "$T/ws/a"
: > "$T/ws/everything.hcl"
printf 'hello\n' > "$T/ws/a/in.txt"
cat > "$T/ws/a/BUILD.hcl" <<'HCL'
genrule "loud" {
  srcs = ["in.txt"]
  outs = ["loud.txt"]
  cmd  = "tr a-z A-Z < $SRCS > $OUT"
}

genrule "big" {
  outs = ["big.bin"]
  cmd  = "head -c 6000000 /dev/zero | tr '\\0' x > $OUT"
}

genrule "tree" {
  srcs     = [":loud"]
  out_dirs = ["t"]
  cmd      = "mkdir -p $OUT_DIR/sub && cp loud.txt $OUT_DIR/sub/copy && : > $OUT_DIR/empty"
}

genrule "joined" {
  srcs = [":tree", ":big"]
  outs = ["joined.txt"]
  cmd  = "cat t/sub/copy > $OUT && wc -c < big.bin | tr -d ' ' >> $OUT"
}

test "check" {
  srcs = [":joined"]
  cmd  = "test -s joined.txt && grep -q 6000000 joined.txt"
}

genrule "broken" {
  outs = ["b"]
  cmd  = "echo to stdout; echo to stderr >&2; exit 4"
}
HCL
CALLS=$T/calls TOKEN=tok "$I" server 127.0.0.1:18982 > "$T/stub.log" 2>&1 &
PIDS="$PIDS $!"
sleep 1
U=grpc://127.0.0.1:18982
ev() {
	c=$1
	shift
	EVERYTHING_CACHE=$T/$c "$EV" -C "$T/ws" "$@" 2>&1
}
out=$(ev c0 build -remote-cache $U //a:loud)
want "without the token: a warning, and it builds" "wrong token (UNAUTHENTICATED); building without it" "$out"
export EVERYTHING_REMOTE_TOKEN=tok
out=$(ev c1 test -remote-cache $U //a:check //a:joined //a:big)
want "cache: the first build runs here and uploads" "4 actions: 4 ran, 0 cached; 1 test: 1 passed" "$out"
out=$(ev c2 test -remote-cache $U //a:check //a:joined //a:big)
want "cache: a second machine runs nothing" "4 actions: 0 ran, 4 cached; 1 test: 1 passed; 5 remote" "$out"
want "cache: the outs came back" "6000000" "$(cat "$T/ws/.everything/out/a/joined.txt")"
if head -c 6000000 /dev/zero | tr '\0' x | cmp -s "$T/ws/.everything/out/a/big.bin" -; then
	echo "ok   cache: a 6 MB blob came back whole, over ByteStream"
else
	echo "FAIL big.bin differs"
	fail=1
fi
printf 'again\n' > "$T/ws/a/in.txt"
out=$(ev c3 test -k -remote-exec $U //a:check //a:joined //a:broken)
want "exec: actions run on the stub" "built  //a:joined" "$out"
want "exec: the summary" "5 actions: 3 ran, 1 cached, 1 failed; 1 test: 1 passed; 6 remote" "$out"
want "exec: a failed action's stdout" "to stdout" "$out"
want "exec: a failed action's stderr" "to stderr" "$out"
want "exec: its exit status" "exit status 4" "$out"
want "exec: what came back" "AGAIN" "$(cat "$T/ws/.everything/out/a/joined.txt")"
out=$(ev c4 test -remote-exec $U //a:check //a:joined)
want "exec: another machine gets it from the cache" "4 actions: 0 ran, 4 cached; 1 test: 1 passed; 5 remote" "$out"
sleep 1.2
echo "     the stub saw: $(cat "$T/calls")"
# The stub refuses an action, a command or a directory protobuf-go
# would encode differently, and platform properties out of order.
if grep -q "isn't encoded\|out of order" "$T/stub.log"; then
	echo "FAIL the stub refused something:"
	grep "isn't encoded\|out of order" "$T/stub.log" | head -3
	fail=1
else
	echo "ok   exec: nothing the stub refused"
fi
NOEXEC=1 CALLS=$T/calls2 "$I" server 127.0.0.1:18983 > "$T/stub2.log" 2>&1 &
PIDS="$PIDS $!"
sleep 1
out=$(ev c5 build -remote-exec grpc://127.0.0.1:18983 //a:loud)
want "a cache that runs nothing refuses -remote-exec" "doesn't run actions" "$out"
unset EVERYTHING_REMOTE_TOKEN

echo "=== TLS"
if openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=localhost" \
	-addext "subjectAltName=DNS:localhost,IP:127.0.0.1" -keyout "$T/key.pem" -out "$T/cert.pem" > /dev/null 2>&1; then
	printf 'tok\n' > "$T/token"
	"$EV" serve -listen 127.0.0.1:18984 -dir "$T/tls-server" -token-file "$T/token" -tls-cert "$T/cert.pem" -tls-key "$T/key.pem" > "$T/tls-serve.log" 2>&1 &
	PIDS="$PIDS $!"
	sleep 1
	"$EV" worker -dir "$T/tls-worker" -j 2 -token-file "$T/token" -ca "$T/cert.pem" grpcs://localhost:18984 > "$T/tls-worker.log" 2>&1 &
	PIDS="$PIDS $!"
	sleep 1
	out=$(CA=$T/cert.pem TOKEN=tok OSFAMILY=$OS "$I" client localhost:18984 2>&1)
	want "grpc-go client over TLS" "PASS client" "$out"
	export EVERYTHING_REMOTE_TOKEN_FILE=$T/token
	out=$(EVERYTHING_REMOTE_CA=$T/cert.pem ev c6 test -remote-exec grpcs://localhost:18984 //a:check //a:joined)
	want "everything over TLS" "4 actions: 4 ran, 0 cached; 1 test: 1 passed; 5 remote" "$out"
	out=$(ev c7 build -remote-cache grpcs://localhost:18984 //a:loud)
	want "a certificate nobody vouches for: a warning" "building without it" "$out"
	out=$(ev c7 build -remote-exec grpc://localhost:18984 //a:loud)
	want "grpc:// to a TLS server: an error" "UNAVAILABLE" "$out"
	unset EVERYTHING_REMOTE_TOKEN_FILE

	echo "=== users and client certificates"
	# An authority of its own for the clients: a build and a worker by
	# their certificates, and a reader by a token.
	issue() { # name
		openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=$1" -keyout "$T/$1.key" -out "$T/$1.csr" > /dev/null 2>&1 &&
			openssl x509 -req -in "$T/$1.csr" -CA "$T/ca.pem" -CAkey "$T/ca.key" -CAcreateserial -days 2 -out "$T/$1.pem" > /dev/null 2>&1
	}
	if openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=clients" \
		-addext "basicConstraints=critical,CA:TRUE" -keyout "$T/ca.key" -out "$T/ca.pem" > /dev/null 2>&1 && issue builder && issue runner && issue stranger; then
		printf 'builder write  cert\nrunner  worker cert\n' > "$T/users"
		reader=$("$EV" token -users "$T/users" -role read ci 2> /dev/null)
		"$EV" serve -listen 127.0.0.1:18985 -dir "$T/mtls-server" -users "$T/users" -tls-cert "$T/cert.pem" -tls-key "$T/key.pem" -tls-client-ca "$T/ca.pem" > "$T/mtls-serve.log" 2>&1 &
		PIDS="$PIDS $!"
		sleep 1
		"$EV" worker -dir "$T/mtls-worker" -j 2 -ca "$T/cert.pem" -cert "$T/runner.pem" -key "$T/runner.key" grpcs://localhost:18985 > "$T/mtls-worker.log" 2>&1 &
		PIDS="$PIDS $!"
		sleep 1
		out=$(CA=$T/cert.pem CERT=$T/builder.pem KEY=$T/builder.key OSFAMILY=$OS "$I" client localhost:18985 2>&1)
		want "grpc-go client with a certificate" "PASS client" "$out"
		out=$(CA=$T/cert.pem OSFAMILY=$OS "$I" client localhost:18985 2>&1)
		want "grpc-go client without one: no connection" "Unavailable" "$out"
		out=$(CA=$T/cert.pem CERT=$T/stranger.pem KEY=$T/stranger.key "$I" client localhost:18985 2>&1)
		want "a certificate that's no user's: Unauthenticated" "Unauthenticated" "$out"
		out=$(CA=$T/cert.pem CERT=$T/runner.pem KEY=$T/runner.key "$I" client localhost:18985 2>&1)
		want "the worker's certificate: no action cache updates" "FAIL capabilities: action cache updates" "$out"
		out=$(CA=$T/cert.pem CERT=$T/stranger.pem KEY=$T/stranger.key TOKEN=$reader "$I" client localhost:18985 2>&1)
		want "a reader's token: no action cache updates" "FAIL capabilities: action cache updates" "$out"
		export EVERYTHING_REMOTE_CA=$T/cert.pem
		out=$(EVERYTHING_REMOTE_CERT=$T/builder.pem EVERYTHING_REMOTE_KEY=$T/builder.key ev c8 test -remote-exec grpcs://localhost:18985 //a:check //a:joined)
		want "everything with a certificate" "4 actions: 4 ran, 0 cached; 1 test: 1 passed; 5 remote" "$out"
		out=$(EVERYTHING_REMOTE_CERT=$T/stranger.pem EVERYTHING_REMOTE_KEY=$T/stranger.key EVERYTHING_REMOTE_TOKEN=$reader ev c9 test -remote-cache grpcs://localhost:18985 //a:check //a:joined)
		want "everything as a reader: from the cache" "4 actions: 0 ran, 4 cached; 1 test: 1 passed; 5 remote" "$out"
		out=$(ev c10 build -remote-exec grpcs://localhost:18985 //a:loud)
		want "everything without a certificate: an error" "UNAVAILABLE" "$out"
		unset EVERYTHING_REMOTE_CA
		want "the server's log names the worker's user" "as runner" "$(cat "$T/mtls-serve.log")"
	else
		echo "skip no openssl that signs a certificate"
	fi
else
	echo "skip no openssl that makes a certificate"
fi

if [ $fail = 0 ]; then
	echo "PASS interop"
else
	echo "FAILED interop"
	for f in "$T"/*.log; do
		echo "--- $f"
		tail -5 "$f"
	done
fi
exit $fail
