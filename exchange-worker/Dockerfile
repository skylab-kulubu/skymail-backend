# skymail-exchange-worker (hub ticket 10): the Go worker and pwsh with
# ExchangeOnlineManagement, every input pinned. Built from the repository's
# root: docker build -f exchange-worker/Dockerfile .
#
# mcr.microsoft.com/powershell has no 7.6 tag (2026-12-04), and
# ExchangeOnlineManagement 3.10.0 and later need PowerShell 7.6 at least: so
# .NET's runtime dependencies (Ubuntu 24.04) and PowerShell's own release
# tarball, checked against its SHA-256, with the module's package from the
# PowerShell Gallery, checked against the Gallery's SHA-512.

# Build stage
FROM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o skymail-exchange-worker ./cmd/skymail-exchange-worker

# PowerShell 7.6.11 and ExchangeOnlineManagement 3.11.1
FROM mcr.microsoft.com/dotnet/runtime-deps:10.0-noble@sha256:14ef568e29509363c849d0817d7cce71220d0c8b14d30911546320c956c09329 AS powershell
# The release's SHA-256 (GitHub's digest of powershell-7.6.11-linux-x64.tar.gz).
ADD --checksum=sha256:8c0150127a24e1d2058b725d205fde9c64217934f9ff7bb1b5e14ccc68a2d798 \
  https://github.com/PowerShell/PowerShell/releases/download/v7.6.11/powershell-7.6.11-linux-x64.tar.gz /tmp/powershell.tar.gz
ADD https://www.powershellgallery.com/api/v2/package/ExchangeOnlineManagement/3.11.1 /tmp/exchangeonlinemanagement.nupkg
# The Gallery's SHA-512 of the package, 8IMi4TYg+EsQ130yDOwofLNIvo/PasQptZ2CHeVe3jOnrtB2P3OYSEadyGTEu1JCuAv5/L/Zqr8qbDCcYoVJ4Q==, in hex.
RUN echo "f08322e13620f84b10d77d320cec287cb348be8fcf6ac429b59d821de55ede33a7aed0763f739848469dc864c4bb5242b80bf9fcbfd9aabf2a6c309c628549e1  /tmp/exchangeonlinemanagement.nupkg" | sha512sum -c - \
  && mkdir -p /opt/microsoft/powershell/7 \
  && tar -xzf /tmp/powershell.tar.gz -C /opt/microsoft/powershell/7 \
  && chmod +x /opt/microsoft/powershell/7/pwsh \
  && POWERSHELL_TELEMETRY_OPTOUT=1 /opt/microsoft/powershell/7/pwsh -NoLogo -NoProfile -NonInteractive -Command \
    "Add-Type -AssemblyName System.IO.Compression.FileSystem; \
     \$dest = '/opt/microsoft/powershell/7/Modules/ExchangeOnlineManagement/3.11.1'; \
     [System.IO.Compression.ZipFile]::ExtractToDirectory('/tmp/exchangeonlinemanagement.nupkg', \$dest); \
     foreach (\$name in '_rels', 'package', '[Content_Types].xml', 'ExchangeOnlineManagement.nuspec') { Remove-Item -Recurse -Force -ErrorAction SilentlyContinue -LiteralPath (Join-Path \$dest \$name) }; \
     if ((Get-Content -Raw (Join-Path \$dest 'ExchangeOnlineManagement.psd1')) -notmatch \"ModuleVersion\\s*=\\s*.3\\.11\\.1.\") { exit 1 }" \
  && rm /tmp/powershell.tar.gz /tmp/exchangeonlinemanagement.nupkg

# Final stage
FROM mcr.microsoft.com/dotnet/runtime-deps:10.0-noble@sha256:14ef568e29509363c849d0817d7cce71220d0c8b14d30911546320c956c09329
ENV POWERSHELL_TELEMETRY_OPTOUT=1 \
    POWERSHELL_UPDATECHECK=Off \
    DOTNET_CLI_TELEMETRY_OPTOUT=1
COPY --from=powershell /opt/microsoft/powershell /opt/microsoft/powershell
RUN ln -s /opt/microsoft/powershell/7/pwsh /usr/bin/pwsh \
  && pwsh -NoLogo -NoProfile -NonInteractive -Command \
    "Import-Module ExchangeOnlineManagement -ErrorAction Stop; if ((Get-Module ExchangeOnlineManagement).Version -ne [version] '3.11.1') { exit 1 }" \
  && rm -rf /root/.cache /root/.local
WORKDIR /app
COPY --from=builder /app/skymail-exchange-worker /app/skymail-exchange-worker
COPY exchange-worker/exchange.ps1 /app/exchange.ps1
# The licence and the notice of the code copied from skynotify-backend travel with the binary.
COPY LICENSE THIRD_PARTY_NOTICES.md /app/
# The image's non-root user (.NET's app, UID 1654); pwsh's caches go to its home.
USER $APP_UID
ENV HOME=/home/app
EXPOSE 3001
ENV EXCHANGE_WORKER_PORT=3001
# Liveness: the process answers GET /healthz (RabbitMQ and Exchange are
# reported there and in /metrics, not required: a restart brings neither
# back). No curl or wget needed.
HEALTHCHECK --interval=15s --timeout=5s --start-period=30s --retries=4 \
  CMD ["/app/skymail-exchange-worker", "healthcheck"]
# On SIGTERM a command in hand goes back to the queue unacked; it stops
# within 25 s: give the service a stop grace period of 30 s. The binary is
# the entrypoint, so `docker run … <image> prova` (hub ticket 09) and
# `… healthcheck` run its subcommands.
ENTRYPOINT ["/app/skymail-exchange-worker"]
