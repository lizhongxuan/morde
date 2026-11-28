#!/usr/bin/env bash
# Build the Morde Speech macOS helper. SpeechAnalyzer is used only at runtime on macOS 26+.
#
#   mac/speech-helper/build.sh
#
# ARCHS defaults to the current arm64 development target. Set ARCHS="arm64 x86_64" for a
# universal helper. The native speech model stays system-managed; it is never copied into
# this app bundle.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
out="${OUT_DIR:-$here/build}"
name="Morde Speech"
identifier="io.morde.client.speech"
min="${MACOSX_DEPLOYMENT_TARGET:-12.3}"
version="${VERSION:-0.1.0}"
archs="${ARCHS:-arm64}"
app="$out/$name.app"
sdk="$(xcrun --show-sdk-path --sdk macosx)"

command -v swiftc >/dev/null || { echo "swiftc is required (install Xcode command line tools)" >&2; exit 1; }
rm -rf "$app" "$out/obj"
mkdir -p "$out/obj" "$app/Contents/MacOS" "$app/Contents/Resources"

for arch in $archs; do
  log="$out/obj/swiftc-$arch.log"
  if ! swiftc -O -swift-version 5 -target "$arch-apple-macos$min" -sdk "$sdk" \
      -module-name MordeSpeech "$here"/Sources/*.swift \
      -framework AppKit -framework AVFoundation -framework Speech \
      -o "$out/obj/$arch" 2>"$log"; then
    cat "$log" >&2
    exit 1
  fi
  if grep -q "warning:" "$log"; then
    cat "$log" >&2
    echo "Swift compiler warnings are treated as errors" >&2
    exit 1
  fi
done

if [[ "$archs" == *" "* ]]; then
  binaries=()
  for arch in $archs; do binaries+=("$out/obj/$arch"); done
  lipo -create "${binaries[@]}" -output "$app/Contents/MacOS/$name"
else
  cp "$out/obj/$archs" "$app/Contents/MacOS/$name"
fi
chmod 755 "$app/Contents/MacOS/$name"

sed "s/__VERSION__/$version/g" "$here/Info.plist" > "$app/Contents/Info.plist"
printf 'APPL????' > "$app/Contents/PkgInfo"
codesign --force --sign - --identifier "$identifier" "$app"
codesign --verify --strict "$app"

echo "== static probe (no microphone access)"
"$app/Contents/MacOS/$name" --probe
lipo -info "$app/Contents/MacOS/$name" 2>/dev/null || true
echo "built $app"
