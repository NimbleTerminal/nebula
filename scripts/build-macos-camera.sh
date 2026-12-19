#!/bin/sh
# Build and ad-hoc sign bin/NebulaCamera.app on macOS with the confined
# AVFoundation ntcamera-worker, nebula CLI, and m18-camera Studio launcher.
set -eu

root=$(pwd)
ntcamera_dir=${NTCAMERA_DIR:-$(GOWORK=off go list -m -f '{{.Dir}}' nimbleterminal.dev/ntcamera)}
if [ -z "$ntcamera_dir" ] || [ ! -f "$ntcamera_dir/internal/avfoundation/Capture.swift" ]; then
    echo "Could not locate ntcamera Capture.swift (set NTCAMERA_DIR or run go mod download)." >&2
    exit 1
fi
ntcamera_dir=$(cd "$ntcamera_dir" && pwd)

contents="$root/bin/NebulaCamera.app/Contents"
mkdir -p "$contents/MacOS"
build=$(mktemp -d "$root/bin/.mac-camera-build.XXXXXXXX")
trap 'rm -rf "$build"' EXIT

xcrun swiftc -parse-as-library -O -emit-library -static \
    -module-cache-path "$build/module-cache" \
    -module-name NTCameraCapture "$ntcamera_dir/internal/avfoundation/Capture.swift" \
    -o "$build/libNTCameraCapture.a"
swiftc=$(xcrun --find swiftc)
swiftlib="$(dirname "$swiftc")/../lib/swift/macosx"

if [ -n "${NTCAMERA_DIR:-}" ]; then
    work_dirs="$ntcamera_dir"
    if [ -d "$root/../ntconfine/pkg/confine" ]; then
        work_dirs="$work_dirs $root/../ntconfine $root/../ntconfine/pkg/confine"
    fi
    # shellcheck disable=SC2086
    (cd "$build" && GOWORK=off go work init $work_dirs)
    (
        cd "$ntcamera_dir"
        CGO_ENABLED=1 GOWORK="$build/go.work" CGO_LDFLAGS="\"-L$build\" \"-L$swiftlib\"" \
            go build -mod=readonly -tags 'ntcamera_macos ntcamera_avfoundation' \
            -o "$contents/MacOS/ntcamera-worker" ./cmd/ntcamera-worker
    )
else
    CGO_ENABLED=1 GOWORK=off CGO_LDFLAGS="\"-L$build\" \"-L$swiftlib\"" \
        go build -mod=readonly -tags 'ntcamera_macos ntcamera_avfoundation' \
        -o "$contents/MacOS/ntcamera-worker" nimbleterminal.dev/ntcamera/cmd/ntcamera-worker
fi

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
