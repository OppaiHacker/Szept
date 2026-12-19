#!/usr/bin/env bash
# End-to-end check that attached videos play in WebKitGTK, the Linux webview.
# Bundles the real mediaURL (frontend/src/lib/frames.ts), makes test videos
# with ffmpeg and plays each one RUNS times in a fresh webview under Xvfb,
# with the env szept-wails sets (main.go). Any run that does not reach
# metadata with a picture fails the check: that is the black 0:00 player.
#
# Needs: bun, ffmpeg (libx264, libx265, libvpx), Xvfb, python-gobject,
# webkitgtk-6.0, gst-libav.  Usage: make e2e-media  (RUNS=5 by default)
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
front=$here/../../frontend
runs=${RUNS:-5}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

cp "$here/page.html" "$work/"
(cd "$front" && bun build src/lib/frames.ts --format esm --outfile "$work/frames.js" >/dev/null)

clip() { # name size codec-args [extra output args]
  ffmpeg -v error -y -f lavfi -i "testsrc2=size=$2:rate=30:duration=4" -f lavfi -i "sine=duration=4" \
    $3 -c:a aac -shortest ${4:-} "$work/$1"
}
clip h264.mp4          1280x720  "-c:v libx264 -pix_fmt yuv420p"
clip h264_vert.mp4     1080x1920 "-c:v libx264 -pix_fmt yuv420p"
clip h264_fast.mp4     1920x1080 "-c:v libx264 -pix_fmt yuv420p" "-movflags +faststart"
clip hevc.mp4          1920x1080 "-c:v libx265 -pix_fmt yuv420p -tag:v hvc1"
clip hevc_fast.mp4     1920x1080 "-c:v libx265 -pix_fmt yuv420p -tag:v hvc1" "-movflags +faststart"
clip hevc10_fast.mp4   1920x1080 "-c:v libx265 -pix_fmt yuv420p10le -tag:v hvc1" "-movflags +faststart"
ffmpeg -v error -y -f lavfi -i "testsrc2=size=1280x720:rate=30:duration=4" -f lavfi -i "sine=duration=4" \
  -c:v libvpx-vp9 -c:a libopus -shortest "$work/vp9.webm"

export WEBKIT_GST_DISABLE_GL_SINK=1 WEBKIT_DISABLE_DMABUF_RENDERER=0 GDK_BACKEND=x11
fail=0
for f in h264.mp4 h264_vert.mp4 h264_fast.mp4 hevc.mp4 hevc_fast.mp4 hevc10_fast.mp4 vp9.webm; do
  ok=0
  for _ in $(seq "$runs"); do
    r=$(timeout -k 2 30 xvfb-run -a dbus-run-session python3 -I "$here/harness.py" "$work" "$f" 2>&1 | grep '^{' || true)
    if [[ $r == *'"rs":4'* || $r == *'"rs":3'* || $r == *'"rs":2'* || $r == *'"rs":1'* ]] && [[ $r != *'"w":0'* ]]; then
      ok=$((ok + 1))
    else
      echo "  $f: ${r:-no report}"
    fi
  done
  printf '%-16s %d/%d\n' "$f" "$ok" "$runs"
  [[ $ok == "$runs" ]] || fail=1
done
exit $fail
