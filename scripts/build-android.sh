#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
sdk=${ANDROID_HOME:-"$HOME/Library/Android/sdk"}
tools="$sdk/build-tools/36.0.0"
jar="$sdk/platforms/android-35/android.jar"
w="$PWD/android/.build"
mkdir -p "$w"/{classes,lib/arm64-v8a} dist
if [[ "$(uname)" == Darwin ]];then export JAVA_HOME=$(/usr/libexec/java_home -v 17); export PATH="$JAVA_HOME/bin:$PATH";fi
if [[ ! -f $w/zxing.jar ]];then curl -fsSL https://repo.maven.apache.org/maven2/com/google/zxing/core/3.5.3/core-3.5.3.jar -o "$w/zxing.jar";fi
echo "8d8064c1636fdaef7189dd9055c7d59950a8940a12f2293956446ec3c109fd82  $w/zxing.jar"|shasum -a 256 -c -
ndk=${ANDROID_NDK_HOME:-"$sdk/ndk/28.2.13676358"}
case "$(uname -s)" in Darwin) host=darwin-x86_64;; Linux) host=linux-x86_64;; *) echo "Unsupported NDK host" >&2; exit 1;; esac
cc="$ndk/toolchains/llvm/prebuilt/$host/bin/aarch64-linux-android26-clang"
[[ -x "$cc" ]] || { echo "Set ANDROID_NDK_HOME to the installed NDK" >&2; exit 1; }
CC="$cc" GOOS=android GOARCH=arm64 CGO_ENABLED=1 go build -ldflags="-s -w" -o "$w/lib/arm64-v8a/libportrelay.so" ./cmd/portrelay
"$tools/aapt2" compile --dir android/res -o "$w/resources.zip"
mkdir -p "$w/assets"
cp android/assets/client.json LICENSE "$w/assets/"
"$tools/aapt2" link -o "$w/app.zip" -I "$jar" --manifest android/AndroidManifest.xml -A "$w/assets" --java "$w/generated" "$w/resources.zip"
javac -source 8 -target 8 -encoding UTF-8 -cp "$jar:$w/zxing.jar" -d "$w/classes" android/src/local/portrelay/*.java "$w/generated/local/portrelay/R.java"
"$tools/d8" --min-api 26 --lib "$jar" --output "$w" "$w"/classes/local/portrelay/*.class "$w/zxing.jar"
(cd "$w" && zip -q app.zip classes.dex lib/arm64-v8a/libportrelay.so)
"$tools/zipalign" -f 4 "$w/app.zip" "$w/aligned.apk"
out=${1:-dist/PortRelay-android-arm64.apk}
mkdir -p "$(dirname "$out")"
ks=${PORTRELAY_KEYSTORE:-"$HOME/.android/portrelay.jks"}
if [[ ! -f "$ks" ]];then
 mkdir -p "$(dirname "$ks")"
 umask 077
 if [[ -z ${PORTRELAY_KS_PASS:-} ]];then openssl rand -hex 24 > "$ks.pass";export PORTRELAY_KS_PASS="$(cat "$ks.pass")";fi
 keytool -genkeypair -alias portrelay -keyalg RSA -keysize 3072 -validity 10000 -keystore "$ks" -storepass:env PORTRELAY_KS_PASS -keypass:env PORTRELAY_KS_PASS -dname 'CN=PortRelay Local'
fi
export PORTRELAY_KS_PASS=${PORTRELAY_KS_PASS:-$(cat "$ks.pass")}
"$tools/apksigner" sign --ks "$ks" --ks-pass env:PORTRELAY_KS_PASS --out "$out" "$w/aligned.apk"
"$tools/apksigner" verify "$out"
