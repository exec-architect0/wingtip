#!/bin/bash
# Fetches and lays out the REAL voice engines and models wingtip uses:
#   piper (TTS) + the en_US-amy-medium voice  — what wingtip speaks with
#   sherpa-onnx CLI (static v1.13.8)          — what wingtip hears with
#   the Parakeet TDT 0.6B v3 int8 STT model
# Everything lands in one directory (default /tmp/voicemodels) exactly
# as scripts/run-full-stack-e2e.sh voice expects:
#   piper/piper, piper/en_US-amy-medium.onnx(+.json),
#   sherpa-parakeet/{encoder,decoder,joiner}.int8.onnx + tokens.txt,
#   sherpa-cli-bin/sherpa-onnx-offline
# Layout is idempotent: existing files are kept, so CI can cache the
# directory and re-run this between cache hits.
set -euo pipefail
DIR=${1:-/tmp/voicemodels}
mkdir -p "$DIR"
cd "$DIR"

fetch() { # fetch <url> <dest> — three tries, HuggingFace rate-limits
  local url=$1 dest=$2 i code
  [ -s "$dest" ] && return 0
  for i in 1 2 3; do
    code=$(curl -sfL --retry 2 -o "$dest.part" "$url" -w "%{http_code}" || echo 000)
    if [ "$code" = "200" ]; then mv "$dest.part" "$dest"; return 0; fi
    echo "fetch $url: HTTP $code (attempt $i)" >&2
    rm -f "$dest.part"
    sleep $((i * 20))
  done
  echo "could not fetch $url" >&2
  return 1
}

# 1. piper binary (release tar: binary + espeak-ng-data + libs)
if [ ! -x piper/piper ]; then
  fetch "https://github.com/rhasspy/piper/releases/latest/download/piper_linux_x86_64.tar.gz" piper.tar.gz
  mkdir -p piper
  tar xzf piper.tar.gz -C piper --strip-components=1
  rm -f piper.tar.gz
fi

# 2. the amy voice. piper's own download URL (per its download.py) is
# HuggingFace — which rate-limits some egress IPs hard (429 for an
# hour straight from this repo's own test sandbox). A GitHub-hosted
# LFS copy of the identical voice is the fallback; both must yield a
# >10MB onnx file, checked below.
if [ ! -s piper/en_US-amy-medium.onnx ] || [ "$(stat -c%s piper/en_US-amy-medium.onnx 2>/dev/null || echo 0)" -lt 10000000 ]; then
  fetch "https://huggingface.co/rhasspy/piper-voices/resolve/v1.0.0/en/en_US/amy/medium/en_US-amy-medium.onnx" \
        piper/en_US-amy-medium.onnx \
  || fetch "https://media.githubusercontent.com/media/Duve3/DaveTTS/main/voices/en_US-amy-medium.onnx" \
           piper/en_US-amy-medium.onnx
fi
if [ ! -s piper/en_US-amy-medium.onnx.json ]; then
  fetch "https://huggingface.co/rhasspy/piper-voices/resolve/v1.0.0/en/en_US/amy/medium/en_US-amy-medium.onnx.json" \
        piper/en_US-amy-medium.onnx.json \
  || fetch "https://raw.githubusercontent.com/Duve3/DaveTTS/main/voices/en_US-amy-medium.onnx.json" \
           piper/en_US-amy-medium.onnx.json
fi

# 3. sherpa-onnx static CLI (the STT engine binary wingtip execs)
if [ ! -x sherpa-cli-bin/sherpa-onnx-offline ]; then
  fetch "https://github.com/k2-fsa/sherpa-onnx/releases/download/v1.13.8/sherpa-onnx-v1.13.8-linux-x64-static-no-tts.tar.bz2" sherpa-cli.tar.bz2
  mkdir -p sherpa-cli-unp sherpa-cli-bin
  tar xjf sherpa-cli.tar.bz2 -C sherpa-cli-unp --strip-components=1
  mv sherpa-cli-unp/bin/sherpa-onnx-offline sherpa-cli-bin/
  rm -rf sherpa-cli-unp sherpa-cli.tar.bz2
fi

# 3b. the sherpa-onnx shared library: the in-process recognizer (the
# CLI reloads the 600M-param model per utterance, ~10 s of latency).
# Lives in <dir>/sherpa-lib/, where internal/voice looks for it.
if [ ! -s sherpa-lib/libsherpa-onnx-c-api.so ]; then
  fetch "https://github.com/k2-fsa/sherpa-onnx/releases/download/v1.13.8/sherpa-onnx-v1.13.8-linux-x64-shared-no-tts-lib.tar.bz2" sherpa-shared.tar.bz2
  mkdir -p sherpa-lib sherpa-shared-unp
  tar xjf sherpa-shared.tar.bz2 -C sherpa-shared-unp --strip-components=1
  cp sherpa-shared-unp/lib/libsherpa-onnx-c-api.so sherpa-lib/ 2>/dev/null || true
  cp sherpa-shared-unp/lib/libonnxruntime.so sherpa-lib/ 2>/dev/null || true
  rm -rf sherpa-shared-unp sherpa-shared.tar.bz2
fi

# 4. the Parakeet STT model (the exact tarball `wingtip voice init` uses)
if [ ! -e sherpa-parakeet/tokens.txt ]; then
  fetch "https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/sherpa-onnx-nemo-parakeet-tdt-0.6b-v3-int8.tar.bz2" parakeet.tar.bz2
  mkdir -p sherpa-parakeet
  tar xjf parakeet.tar.bz2 -C sherpa-parakeet --strip-components=1
  rm -rf parakeet.tar.bz2
fi

echo "voice models ready in $DIR:"
ls -la piper/piper piper/en_US-amy-medium.onnx sherpa-cli-bin/sherpa-onnx-offline \
       sherpa-parakeet/encoder.int8.onnx sherpa-lib/libsherpa-onnx-c-api.so 2>/dev/null
