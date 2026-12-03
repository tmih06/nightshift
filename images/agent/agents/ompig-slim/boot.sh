# shellcheck shell=sh
# Inlined into the ompig-slim template's start command by k8s/warmpool.sh, after
# the logins are untarred. Keep lines within 70 columns.
# Seed ompig-slim's auth.json from the Devin placeholder when present,
# so ompig-slim adopts it on first start without an interactive login.
f=$HOME/.local/share/devin/credentials.toml
d=$HOME/.pi/agent
if [ -f "$f" ] && [ ! -f "$d/agent.db" ] &&
  [ ! -f "$d/auth.json" ]; then
  k=$(awk -F'"' '/windsurf_api_key/{print $2; exit}' "$f")
  if [ -n "$k" ]; then
    mkdir -p "$d"
    chmod 700 "$d"
    jq -n --arg k "$k" \
      '{devin:{type:"oauth",access:$k,refresh:$k,
        expires:9007199254740991,email:"nightshift@proxy.local"}}' \
      > "$d/auth.json.tmp"
    chmod 600 "$d/auth.json.tmp"
    mv "$d/auth.json.tmp" "$d/auth.json"
  fi
fi
