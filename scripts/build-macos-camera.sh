#!/bin/sh
# Build and ad-hoc sign bin/NebulaCamera.app on macOS with the confined
# AVFoundation ntcamera-worker, nebula CLI, and m18-camera Studio launcher.
set -eu

root=$(pwd)
ntcamera_dir=${NTCAMERA_DIR:-"$root/../ntcamera"}
if [ ! -f "$ntcamera_dir/internal/avfoundation/Capture.swift" ]; then
    echo "Set NTCAMERA_DIR to the sibling ntcamera checkout (expected $ntcamera_dir)." >&2
    exit 1
fi
ntcamera_dir=$(cd "$ntcamera_dir" && pwd)

contents="$root/bin/NebulaCamera.app/Contents"
mkdir -p "$contents/MacOS"
build=$(mktemp -d "$root/bin/.mac-camera-build.XXXXXXXX")
trap 'rm -rf "$build"' EXIT

xcrun swiftc -parse-as-library -O -emit-library -static \
    -module-name NTCameraCapture "$ntcamera_dir/internal/avfoundation/Capture.swift" \
    -o "$build/libNTCameraCapture.a"
swiftc=$(xcrun --find swiftc)
swiftlib="$(dirname "$swiftc")/../lib/swift/macosx"

(cd "$build" && GOWORK=off go work init "$ntcamera_dir" "$root/../ntconfine" "$root/../ntconfine/pkg/confine")
(
    cd "$ntcamera_dir"
    CGO_ENABLED=1 GOWORK="$build/go.work" CGO_LDFLAGS="\"-L$build\" \"-L$swiftlib\"" \
        go build -mod=readonly -tags 'ntcamera_macos ntcamera_avfoundation' \
        -o "$contents/MacOS/ntcamera-worker" ./cmd/ntcamera-worker
)

CGO_ENABLED=0 GOWORK=off go build -mod=readonly -tags ntcamera_macos \
    -o "$contents/MacOS/m18-camera" ./examples/m18-camera
CGO_ENABLED=0 GOWORK=off go build -mod=readonly -tags ntcamera_macos \
    -o "$contents/MacOS/nebula" ./cmd/nebula

cat > "$contents/Info.plist" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleIdentifier</key><string>dev.nimbleterminal.nebula.camera</string>
    <key>CFBundleName</key><string>Nebula Camera Studio</string>
    <key>CFBundleExecutable</key><string>m18-camera</string>
    <key>CFBundlePackageType</key><string>APPL</string>
    <key>CFBundleVersion</key><string>1</string>
    <key>NSCameraUsageDescription</key><string>Stream the selected camera into Nebula Studio when camera:* capability is granted.</string>
</dict>
</plist>
EOF

cat > "$build/camera.entitlements" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>com.apple.security.device.camera</key><true/>
</dict>
</plist>
EOF

identity=${MACOS_SIGN_IDENTITY:--}
codesign --force --options runtime --sign "$identity" --entitlements "$build/camera.entitlements" \
    --identifier dev.nimbleterminal.nebula.camera.worker "$contents/MacOS/ntcamera-worker"
codesign --force --options runtime --sign "$identity" --entitlements "$build/camera.entitlements" \
    --identifier dev.nimbleterminal.nebula.cli "$contents/MacOS/nebula"
codesign --force --options runtime --sign "$identity" --entitlements "$build/camera.entitlements" \
    "$contents/.."
codesign --verify --deep --strict "$contents/.."
echo "Built and signed $root/bin/NebulaCamera.app"
