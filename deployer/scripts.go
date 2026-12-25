package deployer

// The scripts that run on the server. They are plain POSIX sh, need git and
// tar, and take their values as arguments. $1 is always deploy_path.

const lockScript = `
umask 022
lock=$1/deploy.lock
mkdir -p "$1/releases" "$1/shared" || exit 1
if ! mkdir "$lock" 2>/dev/null; then
	[ -d "$lock" ] || { echo "cannot write to $1" >&2; exit 1; }
	echo "another deploy is running: $(cat "$lock/owner" 2>/dev/null)" >&2
	pid=$(cat "$lock/pid" 2>/dev/null)
	if [ -n "$pid" ] && ! ps -p "$pid" >/dev/null 2>&1; then
		echo "its process is gone (was the server restarted?), if so: rm -r $lock" >&2
	fi
	exit 1
fi
# Somebody may have removed a lock that hung, and taken it.
trap '[ "$(cat "$lock/pid" 2>/dev/null)" != $$ ] || rm -rf "$lock"' EXIT
trap 'exit 1' HUP INT TERM PIPE
echo $$ >"$lock/pid"
echo "$2" >"$lock/owner"
echo locked
cat >/dev/null
`

// Prints "current <link target>" and one "release <name> <state> <revision>"
// per release, oldest first.
const stateScript = `
cd "$1" 2>/dev/null || exit 0
if [ -L current ]; then
	echo "current $(readlink current)"
elif [ -e current ]; then
	echo "$1/current exists and is not a symlink" >&2
	exit 1
fi
for dir in releases/*/; do
	[ -d "$dir" ] || continue
	state=unfinished
	[ -e "$dir/.deploy-ok" ] && state=ok
	echo "release $(basename "$dir") $state $(cat "$dir/REVISION" 2>/dev/null)"
done
`

// Prints the revision to deploy: $4, which must be on the branch, or the end of
// the branch.
const fetchScript = `
set -e
export GIT_TERMINAL_PROMPT=0
git init -q --bare "$1/repo"
git --git-dir="$1/repo" fetch -q --force --no-tags -- "$2" "+refs/heads/$3:refs/heads/deploy" >&2
revision=$(git --git-dir="$1/repo" rev-parse --verify -q "${4:-refs/heads/deploy}^{commit}") &&
	git --git-dir="$1/repo" merge-base --is-ancestor "$revision" refs/heads/deploy ||
	{ echo "commit $4 is not on branch $3" >&2; exit 1; }
echo "$revision"
`

// The archive goes through a file because sh does not report a git that fails
// on the left side of a pipe.
const extractScript = `
set -e
dir=$1/releases/$2
mkdir "$dir"
git --git-dir="$1/repo" archive -o "$dir.tar" "$3"
tar -xf "$dir.tar" -C "$dir"
rm "$dir.tar"
rm -f "$dir/.deploy-ok"
echo "$3" >"$dir/REVISION"
`

// The first deploy fills shared/ from the repository, if the path is there.
const shareScript = `
set -e
src=$1/shared/$3
dst=$1/releases/$2/$3
if [ ! -e "$src" ]; then
	mkdir -p "$(dirname "$src")"
	if [ -e "$dst" ]; then
		rm -rf "$src.new"
		cp -Rp "$dst" "$src.new"
		mv "$src.new" "$src"
	elif [ "$4" = dir ]; then
		mkdir "$src"
	else
		echo "$src does not exist, create it first" >&2
		exit 1
	fi
fi
rm -rf "$dst"
mkdir -p "$(dirname "$dst")"
ln -s "$src" "$dst"
`

const stepScript = `
cd "$1" && cd -P "$2" || exit 1 # $2 may be absolute, see switchScript
export DEPLOY_PATH="$1" RELEASE="$3" REVISION="$4"
exec sh -ec "$5"
`

// rename(2) replaces the link in one step, "ln -sfn" would remove it first.
// GNU and busybox call the option for that -T, BSD and macOS -h.
//
// $2 is where the link was or shall go, "" removes it. $3 is the release that
// is given up: when current points elsewhere by now, somebody else has deployed.
const switchScript = `
live=$(readlink "$1/current")
if [ -n "$3" ] && [ "$live" != "$3" ] && [ "$live" != "$2" ]; then
	echo "current was pointed to ${live:-nothing} by somebody else and stays so" >&2
	exit 1
fi
if [ -z "$2" ]; then
	rm -f "$1/current"
	exit
fi
rm -f "$1/current.new"
ln -s "$2" "$1/current.new" || exit 1
err=$(mv -Tf "$1/current.new" "$1/current" 2>&1) ||
	mv -fh "$1/current.new" "$1/current" 2>/dev/null ||
	{ echo "$err" >&2; exit 1; }
`

const markScript = `: >"$1/releases/$2/.deploy-ok"`

const removeScript = `
path=$1
shift
for name in "$@"; do
	rm -rf "$path/releases/$name" "$path/releases/$name.tar" || failed=1
done
[ -z "$failed" ]
`
