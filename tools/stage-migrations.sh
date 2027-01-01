#!/bin/sh
# Stage ordered data migrations from SRC_DIR into BUNDLE_DIR/migration/ and
# generate the v1.1.0-compatible migration/migrate.sh dispatcher.
#
#   sh tools/stage-migrations.sh SRC_DIR BUNDLE_DIR
set -eu

SRC_DIR=${1:-}
BUNDLE_DIR=${2:-}

if [ -z "$BUNDLE_DIR" ]; then
    echo "stage-migrations: usage: stage-migrations.sh SRC_DIR BUNDLE_DIR" >&2
    exit 2
fi

if [ -z "$SRC_DIR" ]; then
    exit 0
fi

if [ ! -d "$SRC_DIR" ]; then
    echo "stage-migrations: $SRC_DIR is not a directory" >&2
    exit 1
fi

staged_names=
count=0

has_name() {
    want=$1
    for existing in $staged_names; do
        if [ "$existing" = "$want" ]; then
            return 0
        fi
    done
    return 1
}

copy_migration_tree() (
    src=$1
    dst=$2
    mkdir -p "$dst"
    for item in "$src"/* "$src"/.*; do
        item_base=$(basename "$item")
        case "$item_base" in
        . | .. | ._* | '*' | '.*')
            [ -e "$item" ] || [ -L "$item" ] || continue
            case "$item_base" in . | .. | ._*) continue ;; esac
            ;;
        esac
        if [ -L "$item" ]; then
            echo "stage-migrations: symlink $item is not supported" >&2
            exit 1
        fi
        if [ -d "$item" ]; then
            copy_migration_tree "$item" "$dst/$item_base"
        elif [ -f "$item" ]; then
            cp "$item" "$dst/$item_base"
            chmod 0644 "$dst/$item_base"
        else
            echo "stage-migrations: $item is not a regular file or directory" >&2
            exit 1
        fi
    done
)

# Collect and validate entries in deterministic ASCII order.
entries_file=$(mktemp "${TMPDIR:-/tmp}/capsulad-stage-migrations.XXXXXX")
trap 'rm -f "$entries_file"' EXIT HUP INT TERM

for p in "$SRC_DIR"/*; do
    [ -e "$p" ] || [ -L "$p" ] || continue
    base=$(basename "$p")
    case "$base" in
    ._*) continue ;;
    esac
    printf '%s\n' "$base"
done | LC_ALL=C sort > "$entries_file"

while IFS= read -r base; do
    [ -n "$base" ] || continue
    p="$SRC_DIR/$base"
    if [ -L "$p" ]; then
        echo "stage-migrations: symlink $p is not supported" >&2
        exit 1
    fi
    if [ "$base" = "migrate.sh" ]; then
        echo "stage-migrations: $p uses the reserved dispatcher name migrate.sh; rename it (e.g. 0001-description.sh)" >&2
        exit 1
    fi
    case "$base" in
    *[[:space:]]*)
        echo "stage-migrations: $p must not contain whitespace" >&2
        exit 1
        ;;
    esac
    if [ -d "$p" ]; then
        script="$p/migrate.sh"
        if [ ! -f "$script" ] || [ -L "$script" ]; then
            echo "stage-migrations: directory $p must contain a regular migrate.sh" >&2
            exit 1
        fi
        if has_name "$base"; then
            echo "stage-migrations: duplicate migration id $base" >&2
            exit 1
        fi
        sh -n "$script" || {
            echo "stage-migrations: $script is not a valid POSIX shell script" >&2
            exit 1
        }
        mkdir -p "$BUNDLE_DIR/migration"
        copy_migration_tree "$p" "$BUNDLE_DIR/migration/$base"
        chmod 0755 "$BUNDLE_DIR/migration/$base/migrate.sh"
        staged_names="$staged_names $base"
        count=$((count + 1))
    elif [ -f "$p" ]; then
        case "$base" in
        *.sh)
            id=${base%.sh}
            if [ -z "$id" ]; then
                echo "stage-migrations: $p has an empty migration id" >&2
                exit 1
            fi
            if has_name "$id"; then
                echo "stage-migrations: duplicate migration id $id" >&2
                exit 1
            fi
            sh -n "$p" || {
                echo "stage-migrations: $p is not a valid POSIX shell script" >&2
                exit 1
            }
            mkdir -p "$BUNDLE_DIR/migration"
            cp "$p" "$BUNDLE_DIR/migration/$base"
            chmod 0755 "$BUNDLE_DIR/migration/$base"
            staged_names="$staged_names $id"
            count=$((count + 1))
            ;;
        *)
            # Non-.sh files (such as README.md) are not migrations.
            ;;
        esac
    else
        echo "stage-migrations: $p is not a regular file or directory" >&2
        exit 1
    fi
done < "$entries_file"

if [ "$count" -eq 0 ]; then
    exit 0
fi

cat > "$BUNDLE_DIR/migration/migrate.sh" <<'EOF'
#!/bin/sh
# capsulad-migration-dispatcher
# Compatibility entrypoint for capsulad v1.1.0 deployers upgrading to a
# multi-script bundle. Newer deployers execute sibling migrations directly.
set -eu
dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
cli="${CAPSULAD_DATA_DIR:?CAPSULAD_DATA_DIR is required}/capsulad-cli"
if [ ! -x "$cli" ]; then
    echo "migration dispatcher: installed CLI $cli not found" >&2
    exit 1
fi
set -- -data-dir "$CAPSULAD_DATA_DIR" migrate run "$dir"
[ -n "${CAPSULAD_PLATFORM:-}" ] && set -- "$@" -platform "$CAPSULAD_PLATFORM"
[ -n "${CAPSULAD_FROM_VERSION:-}" ] && set -- "$@" -from-version "$CAPSULAD_FROM_VERSION"
[ -n "${CAPSULAD_TO_VERSION:-}" ] && set -- "$@" -to-version "$CAPSULAD_TO_VERSION"
exec "$cli" "$@"
EOF
chmod 0755 "$BUNDLE_DIR/migration/migrate.sh"
sh -n "$BUNDLE_DIR/migration/migrate.sh"

printf 'migrations (%d):%s (from %s)\n' "$count" "$staged_names" "$SRC_DIR"
