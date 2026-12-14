# shellcheck shell=bash
# Sourced by smoke-test.sh and soak-test.sh after WS_URL is set. The --resolve and
# proxy cases dial the synthetic host "mock" (Go never proxies loopback names), so
# derive from WS_URL where that name has to land:
#   MOCK_URL      ws://mock:PORT
#   MOCK_RESOLVE  mock:PORT:IP  (a --resolve value)

_addr="${WS_URL#*://}"
_addr="${_addr%%[/?#]*}"
_port=80
if [[ "$_addr" =~ :([0-9]+)$ ]]; then
	_port="${BASH_REMATCH[1]}"
	_addr="${_addr%:*}"
fi
# --resolve takes an IP literal, so a host name has to be looked up. A failed lookup
# (getent is not on macOS) leaves the address empty, failing only the rows that use it.
case "$_addr" in
	localhost) _addr=127.0.0.1 ;;
	\[*\]) _addr="${_addr:1:${#_addr}-2}" ;;
	*[!0-9.]*)
		_host="$_addr"
		_addr="$(getent ahostsv4 "$_host" | awk 'NR == 1 { print $1 }')" ||
			echo "mock-addr.sh: cannot resolve '$_host' from WS_URL" >&2
		;;
esac

# shellcheck disable=SC2034  # read by the sourcing script
MOCK_URL="ws://mock:$_port" MOCK_RESOLVE="mock:$_port:$_addr"
unset _addr _host _port
