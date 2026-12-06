#!/usr/bin/env bash
# Build and code-sign /Applications/BuilderMesh.app so macOS TCC (Automation)
# and Login Items attribute `bmesh serve` to "BuilderMesh" rather than a bare
# binary.
#
# Usage:
#   contrib/launchd/build-macos-app.sh [--install-agent]
#
# Env:
#   BMESH_SIGN_IDENTITY  Keychain code-signing identity (default: "Rick Local Code Signing")
#   BMESH_APP_DIR        Install directory (default: "/Applications")
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
APP_DIR="${BMESH_APP_DIR:-/Applications}"
APP_NAME="BuilderMesh"
BUNDLE_ID="com.buildermesh.bmesh"
EXECUTABLE="BuilderMesh"
APP_PATH="$APP_DIR/$APP_NAME.app"
SIGN_IDENTITY="${BMESH_SIGN_IDENTITY:-Rick Local Code Signing}"
INSTALL_AGENT=0

for arg in "$@"; do
    case "$arg" in
        --install-agent) INSTALL_AGENT=1 ;;
        -h|--help)
            sed -n '2,11p' "$0" | sed 's/^# \{0,1\}//'
            exit 0
            ;;
        *)
            echo "Unknown argument: $arg" >&2
            exit 2
            ;;
    esac
done

VERSION="1.0.0"
if command -v git >/dev/null 2>&1; then
    TAG="$(git -C "$SCRIPT_DIR/../.." describe --tags --abbrev=0 2>/dev/null || true)"
    if [[ -n "$TAG" ]]; then
        VERSION="${TAG#v}"
    fi
fi

mkdir -p "$APP_PATH/Contents/MacOS"

clang -O2 -Wall -Wextra \
    -o "$APP_PATH/Contents/MacOS/$EXECUTABLE" \
    "$SCRIPT_DIR/BuilderMesh.c"

cat > "$APP_PATH/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleDevelopmentRegion</key>
    <string>en</string>
    <key>CFBundleDisplayName</key>
    <string>$APP_NAME</string>
    <key>CFBundleExecutable</key>
    <string>$EXECUTABLE</string>
    <key>CFBundleIdentifier</key>
    <string>$BUNDLE_ID</string>
    <key>CFBundleInfoDictionaryVersion</key>
    <string>6.0</string>
    <key>CFBundleName</key>
    <string>$APP_NAME</string>
    <key>CFBundlePackageType</key>
    <string>APPL</string>
    <key>CFBundleShortVersionString</key>
    <string>$VERSION</string>
    <key>CFBundleVersion</key>
    <string>1</string>
    <key>LSMinimumSystemVersion</key>
    <string>13.0</string>
    <key>LSUIElement</key>
    <true/>
    <key>NSAppleEventsUsageDescription</key>
    <string>BuilderMesh displays native confirmation dialogs via osascript when signing roster and host operations.</string>
</dict>
</plist>
EOF

RESOLVED_IDENTITY=""
if security find-identity -v -p codesigning 2>/dev/null | grep -Fq "\"$SIGN_IDENTITY\""; then
    RESOLVED_IDENTITY="$SIGN_IDENTITY"
else
    SHA1="$(security find-identity -p codesigning 2>/dev/null | awk -v name="\"$SIGN_IDENTITY\"" '$0 ~ name {print $2; exit}')"
    if [[ -n "$SHA1" ]]; then
        RESOLVED_IDENTITY="$SHA1"
        echo "Warning: '$SIGN_IDENTITY' is in your keychain but not yet trusted for Code Signing." >&2
    fi
fi

if [[ -n "$RESOLVED_IDENTITY" ]]; then
    codesign --force --deep --sign "$RESOLVED_IDENTITY" --identifier "$BUNDLE_ID" "$APP_PATH"
else
    echo "Warning: Code signing identity '$SIGN_IDENTITY' not found; falling back to ad-hoc signing." >&2
    codesign --force --deep --sign - --identifier "$BUNDLE_ID" "$APP_PATH"
fi

echo "Built and signed: $APP_PATH (version $VERSION)"

if [[ "$INSTALL_AGENT" -eq 1 ]]; then
    PLIST_DST="$HOME/Library/LaunchAgents/$BUNDLE_ID.plist"
    if [[ ! -f "$PLIST_DST" ]]; then
        echo "Error: $PLIST_DST does not exist; run 'bmesh init --service' first." >&2
        exit 1
    fi

    /usr/libexec/PlistBuddy -c "Set :ProgramArguments:0 $APP_PATH/Contents/MacOS/$EXECUTABLE" "$PLIST_DST"
    /usr/libexec/PlistBuddy -c "Delete :AssociatedBundleIdentifiers" "$PLIST_DST" 2>/dev/null || true
    /usr/libexec/PlistBuddy -c "Add :AssociatedBundleIdentifiers array" "$PLIST_DST"
    /usr/libexec/PlistBuddy -c "Add :AssociatedBundleIdentifiers:0 string $BUNDLE_ID" "$PLIST_DST"

    UID_NUM="$(id -u)"
    launchctl bootout "gui/$UID_NUM/$BUNDLE_ID" 2>/dev/null || true
    for _ in $(seq 1 25); do
        if ! launchctl print "gui/$UID_NUM/$BUNDLE_ID" >/dev/null 2>&1; then
            break
        fi
        sleep 0.2
    done
    launchctl bootstrap "gui/$UID_NUM" "$PLIST_DST"
    echo "Updated and reloaded LaunchAgent: $PLIST_DST"
fi
