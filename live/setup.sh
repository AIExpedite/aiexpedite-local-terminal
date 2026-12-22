#!/usr/bin/env bash
# Installs the second-newest version, and writes LIVE_FROM / LIVE_TO.
set -eo pipefail
addpath() { [ -n "$NOPATH" ] && return 0; if [ "$RUNNER_OS" = Windows ]; then cygpath -w "$1" >> "$GITHUB_PATH"; else echo "$1" >> "$GITHUB_PATH"; fi; }
case $CLI in
  claudeCode) pkg=@anthropic-ai/claude-code; wid=Anthropic.ClaudeCode; cask=claude-code@latest;;
  codex) pkg=@openai/codex; wid=OpenAI.Codex; cask=codex;;
  grok) pkg=@xai-official/grok; wid=xAI.GrokBuild;;
  opencode) pkg=@opencode/cli; wid=Anomaly.OpenCode; [ -n "$V1" ] && pkg=opencode-ai;;
esac
pick() { node -e '
const v=JSON.parse(require("fs").readFileSync(0,"utf8")).filter(x=>/^\d+\.\d+\.\d+$/.test(x));
const c=(a,b)=>{a=a.split(".").map(Number);b=b.split(".").map(Number);return a[0]-b[0]||a[1]-b[1]||a[2]-b[2]};
const top=process.argv[1]; const s=v.sort(c).filter(x=>!top||c(x,top)<=0); console.log(s.at(-2),s.at(-1))' "$1"; }
case $LIVE_METHOD in
npm|native)
  read -r FROM TO < <(npm view $pkg versions --json | pick "$(npm view $pkg version)");;
esac
echo "from=$FROM to=$TO"
case $LIVE_METHOD-$CLI in
npm-*)
  if [ "$RUNNER_OS" != Windows ]; then
    npm config set prefix "$HOME/.npm-global"; echo "$HOME/.npm-global/bin" >> "$GITHUB_PATH"
  fi
  npm install -g --no-audit --no-fund "$pkg@$FROM";;
native-claudeCode)
  if [ "$RUNNER_OS" = Windows ]; then
    pwsh -c "& ([scriptblock]::Create((irm https://claude.ai/install.ps1))) $FROM"
  else curl -fsSL https://claude.ai/install.sh | bash -s "$FROM"; fi
  addpath "$HOME/.local/bin";;
native-grok)
  if [ "$RUNNER_OS" = Windows ]; then
    pwsh -c "& ([scriptblock]::Create((irm https://x.ai/cli/install.ps1))) -Version $FROM"
  else curl -fsSL https://x.ai/cli/install.sh | bash -s "$FROM"; fi
  addpath "$HOME/.grok/bin"; cat ~/.grok/config.toml || true;;
native-opencode)
  curl -fsSL https://opencode.ai/install | bash -s -- --version "$FROM"
  addpath "$HOME/.opencode/bin";;
winget-*)
  winget --version
  winget show --id $wid --exact --versions --source winget --accept-source-agreements --disable-interactivity | tee v.txt
  read -r FROM TO < <(tr -d '\r' < v.txt | awk '/^-+$/{f=1;next} f&&NF{print $1}' | node -e 'console.log(JSON.stringify(require("fs").readFileSync(0,"utf8").trim().split(/\s+/)))' | pick)
  winget install --id $wid --exact --version $FROM --source winget --silent --accept-source-agreements --accept-package-agreements --disable-interactivity
  cygpath -u "$LOCALAPPDATA/Microsoft/WinGet/Links" >> /dev/null; echo "$LOCALAPPDATA\\Microsoft\\WinGet\\Links" >> "$GITHUB_PATH"
  ls -la "$LOCALAPPDATA/Microsoft/WinGet/Links" "$LOCALAPPDATA/Microsoft/WinGet/Packages" || true;;
brew-*)
  # An outdated install from Homebrew's own tap: the definition as it was one
  # version ago, then back to the API, as on a person's Mac.
  brew update -q
  if [ "$CLI" = opencode ]; then repo=homebrew-core; kind=--formula; tok=opencode; f=Formula/o/opencode.rb; tap=homebrew/core
    TO=$(brew info --json=v2 --formula $tok | node -e 'console.log(JSON.parse(require("fs").readFileSync(0)).formulae[0].versions.stable)')
  else repo=homebrew-cask; kind=--cask; tok=$cask; f=Casks/c/$cask.rb; tap=homebrew/cask
    TO=$(brew info --json=v2 --cask $tok | node -e 'console.log(JSON.parse(require("fs").readFileSync(0)).casks[0].version)'); fi
  for sha in $(curl -fsSL "https://api.github.com/repos/Homebrew/$repo/commits?path=$f&per_page=12" -H "Authorization: Bearer $GH_TOKEN" | node -e 'JSON.parse(require("fs").readFileSync(0)).forEach(c=>console.log(c.sha))'); do
    curl -fsSL "https://raw.githubusercontent.com/Homebrew/$repo/$sha/$f" -o old.rb
    v=$(grep -oE '[0-9]+\.[0-9]+\.[0-9]+' old.rb | head -1); [ "$v" != "$TO" ] && break
  done
  FROM=$v; echo "brew from=$FROM to=$TO sha=$sha"
  # A formula's dependencies come from the API first: the one-file tap has none.
  if [ "$CLI" = opencode ]; then
    for d in $(sed -nE 's/^ *depends_on "([^"]+)".*/\1/p' old.rb); do
      mkdir -p deps; first=${d:0:1}; [ "${d:0:3}" = lib ] && first=lib
      curl -fsSL "https://raw.githubusercontent.com/Homebrew/$repo/$sha/Formula/$first/$d.rb" -o deps/$d.rb && echo "dep $d"
    done
  fi
  t="$(brew --repository)/Library/Taps/homebrew/$repo"; mkdir -p "$t/$(dirname $f)"; cp old.rb "$t/$f"
  for d in deps/*.rb; do [ -e "$d" ] || continue; b=$(basename $d); l=${b:0:1}; [ "${b:0:3}" = lib ] && l=lib; mkdir -p "$t/Formula/$l"; cp $d "$t/Formula/$l/$b"; done
  git -C "$t" init -q; git -C "$t" add -A; git -C "$t" -c user.name=t -c user.email=t@t commit -qm t
  HOMEBREW_NO_INSTALL_FROM_API=1 HOMEBREW_NO_AUTO_UPDATE=1 brew install $kind $([ $CLI = opencode ] && echo --ignore-dependencies) $tok
  rm -rf "$t";;
esac
{ echo "LIVE_FROM=$FROM"; echo "LIVE_TO=$TO"; } >> "$GITHUB_ENV"
