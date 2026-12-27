#!/bin/sh
set -eu

: "${CARLINA_SMOKE_BASE_URL:?CARLINA_SMOKE_BASE_URL is required}"
: "${CARLINA_SMOKE_USERNAME:?CARLINA_SMOKE_USERNAME is required}"
: "${CARLINA_SMOKE_PASSWORD_FILE:?CARLINA_SMOKE_PASSWORD_FILE is required}"

command -v curl >/dev/null 2>&1 || { echo "identity smoke requires curl" >&2; exit 1; }
command -v jq >/dev/null 2>&1 || { echo "identity smoke requires jq" >&2; exit 1; }
[ -f "$CARLINA_SMOKE_PASSWORD_FILE" ] || { echo "identity smoke password file must be regular" >&2; exit 1; }

base_url=${CARLINA_SMOKE_BASE_URL%/}
case "$base_url" in
	http://*|https://*) ;;
	*) echo "identity smoke base URL must be absolute http(s)" >&2; exit 1 ;;
esac

scratch_parent=${TMPDIR:-/tmp}
case "$scratch_parent" in
	/*) ;;
	*) echo "TMPDIR must be absolute" >&2; exit 1 ;;
esac
scratch_dir=$(mktemp -d "$scratch_parent/carlina-identity-smoke.XXXXXX")
chmod 0700 "$scratch_dir"
cleanup() {
	case "$scratch_dir" in
		*/carlina-identity-smoke.*)
			rm -f -- "$scratch_dir"/cookies "$scratch_dir"/response.json
			rmdir -- "$scratch_dir" 2>/dev/null || true
			;;
	esac
}
trap cleanup EXIT HUP INT TERM

password=$(sed -e '1s/\r$//' -e '1q' "$CARLINA_SMOKE_PASSWORD_FILE")
[ -n "$password" ] || { echo "identity smoke password is empty" >&2; exit 1; }
login_payload=$(jq -nc --arg username "$CARLINA_SMOKE_USERNAME" --arg password "$password" \
	'{username:$username,password:$password}')
password=''

expect_status() {
	actual=$1
	expected=$2
	label=$3
	if [ "$actual" != "$expected" ]; then
		echo "$label returned HTTP $actual, expected $expected" >&2
		exit 1
	fi
}

# A browser-origin login from another site must fail before authentication.
status=$(curl --silent --show-error --output "$scratch_dir/response.json" --write-out '%{http_code}' \
	--header 'Accept: application/json' --header 'Content-Type: application/json' \
	--header 'Origin: https://cross-site.invalid' --header 'Sec-Fetch-Site: cross-site' \
	--data "$login_payload" "$base_url/api/v1/auth/login")
expect_status "$status" 403 "cross-site login"

status=$(curl --silent --show-error --output "$scratch_dir/response.json" --write-out '%{http_code}' \
	--cookie-jar "$scratch_dir/cookies" --header 'Accept: application/json' \
	--header 'Content-Type: application/json' --header "Origin: $base_url" \
	--header 'Sec-Fetch-Site: same-origin' --data "$login_payload" "$base_url/api/v1/auth/login")
login_payload=''
expect_status "$status" 200 "local login"
jq --exit-status --arg username "$CARLINA_SMOKE_USERNAME" \
	'.authenticated == true and .user.username == $username and (.csrf_token | length > 20)' \
	"$scratch_dir/response.json" >/dev/null
csrf_token=$(jq --raw-output '.csrf_token' "$scratch_dir/response.json")

status=$(curl --silent --show-error --output "$scratch_dir/response.json" --write-out '%{http_code}' \
	--cookie "$scratch_dir/cookies" --cookie-jar "$scratch_dir/cookies" \
	--header 'Accept: application/json' "$base_url/api/v1/auth/session")
expect_status "$status" 200 "session lookup"
jq --exit-status --arg username "$CARLINA_SMOKE_USERNAME" \
	'.authenticated == true and .user.username == $username' "$scratch_dir/response.json" >/dev/null

status=$(curl --silent --show-error --output "$scratch_dir/response.json" --write-out '%{http_code}' \
	--cookie "$scratch_dir/cookies" --header 'Accept: application/json' "$base_url/api/v1/admin/users")
expect_status "$status" 200 "administrator directory"
jq --exit-status '.users | length >= 1' "$scratch_dir/response.json" >/dev/null

if [ -n "${CARLINA_SMOKE_CREATE_USERNAME:-}" ]; then
	command -v openssl >/dev/null 2>&1 || { echo "user mutation smoke requires openssl" >&2; exit 1; }
	new_password=$(openssl rand -base64 30 | tr -d '\r\n')
	create_payload=$(jq -nc --arg username "$CARLINA_SMOKE_CREATE_USERNAME" --arg password "$new_password" \
		'{username:$username,display_name:"Identity Smoke User",system_role:"user",password:$password}')
	new_password=''
	status=$(curl --silent --show-error --output "$scratch_dir/response.json" --write-out '%{http_code}' \
		--cookie "$scratch_dir/cookies" --header 'Accept: application/json' \
		--header 'Content-Type: application/json' --header "X-CSRF-Token: $csrf_token" \
		--header "Origin: $base_url" --data "$create_payload" "$base_url/api/v1/admin/users")
	create_payload=''
	expect_status "$status" 201 "local user creation"
	created_user_id=$(jq --raw-output '.id' "$scratch_dir/response.json")
	status=$(curl --silent --show-error --output "$scratch_dir/response.json" --write-out '%{http_code}' \
		--cookie "$scratch_dir/cookies" --header 'Accept: application/json' \
		--header 'Content-Type: application/json' --header "X-CSRF-Token: $csrf_token" \
		--header "Origin: $base_url" --data '{}' \
		"$base_url/api/v1/admin/users/$created_user_id/disable")
	expect_status "$status" 204 "local user disable"
fi

# The prior response may be an admin mutation; reload the session projection.
status=$(curl --silent --show-error --output "$scratch_dir/response.json" --write-out '%{http_code}' \
	--cookie "$scratch_dir/cookies" --header 'Accept: application/json' "$base_url/api/v1/auth/session")
expect_status "$status" 200 "session reload"
library_ids=$(jq -c '[.memberships[].library_id]' "$scratch_dir/response.json")
if [ "$library_ids" != '[]' ]; then
	map_payload=$(jq -nc --argjson library_ids "$library_ids" '{library_ids:$library_ids}')
	status=$(curl --silent --show-error --output "$scratch_dir/response.json" --write-out '%{http_code}' \
		--cookie "$scratch_dir/cookies" --header 'Accept: application/json' \
		--header 'Content-Type: application/json' --header "X-CSRF-Token: $csrf_token" \
		--header "Origin: $base_url" --data "$map_payload" "$base_url/api/v1/maps/filter")
	expect_status "$status" 201 "map filter issue"
	map_filter=$(jq --raw-output '.filter_token' "$scratch_dir/response.json")
	status=$(curl --silent --show-error --output "$scratch_dir/response.json" --write-out '%{http_code}' \
		--header 'Accept: application/json' --header "X-Carlina-Map-Filter: $map_filter" \
		"$base_url/api/v1/maps/viewport?bbox=-10,35,31,61&zoom=4")
	expect_status "$status" 200 "authorized map viewport"
	jq --exit-status '.type == "FeatureCollection" and .contract_version == "places-v1"' \
		"$scratch_dir/response.json" >/dev/null
	map_filter=''
fi

status=$(curl --silent --show-error --output "$scratch_dir/response.json" --write-out '%{http_code}' \
	--cookie "$scratch_dir/cookies" --cookie-jar "$scratch_dir/cookies" \
	--header 'Accept: application/json' --header 'Content-Type: application/json' \
	--header "X-CSRF-Token: $csrf_token" --header "Origin: $base_url" \
	--data '{}' "$base_url/api/v1/auth/logout")
csrf_token=''
expect_status "$status" 200 "logout"

status=$(curl --silent --show-error --output "$scratch_dir/response.json" --write-out '%{http_code}' \
	--cookie "$scratch_dir/cookies" --header 'Accept: application/json' "$base_url/api/v1/auth/session")
expect_status "$status" 200 "post-logout session lookup"
jq --exit-status '.authenticated == false' "$scratch_dir/response.json" >/dev/null

echo "identity smoke: ok"
