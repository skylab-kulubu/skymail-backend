# skymail-exchange-worker's Exchange side (hub ticket 10, e-skylab ADR 0104).
#
# The Go process (internal/exchangeworker, pwsh.go) runs this script once and
# keeps it: JSON lines on stdin and stdout, nothing else read.
#   1. The first line in is the session's:
#        {"certificate": PEM, "key": PEM (PKCS #8), "app_id", "organization", "mailbox"}
#      The certificate and its key come this way, never through argv or the
#      environment. The answer is {"ready": true}, or {"ready": false,
#      "class", "permanent"} and the script exits.
#   2. Each later line is a request {"id", "op", "alias"?, "target"?}, answered
#      by {"id", "ok": true, "already"?, "present"?} or {"id", "ok": false,
#      "class", "permanent"}:
#        add / remove   the alias on the mailbox (the only mailbox it changes)
#        has            whether the mailbox has the alias
#        read           Get-Mailbox of the mailbox
#        probe_other_write, probe_param   prova's checks that must be refused
# Exchange's own error text never leaves this script: it may quote an address,
# so it is reduced to a class (Get-FailureClass) and dropped.

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
$WarningPreference = 'SilentlyContinue'
$InformationPreference = 'SilentlyContinue'
$VerbosePreference = 'SilentlyContinue'
$DebugPreference = 'SilentlyContinue'

function Send-Line([hashtable] $Value) {
    [Console]::Out.WriteLine(($Value | ConvertTo-Json -Compress -Depth 3))
    [Console]::Out.Flush()
}

# Get-FailureClass reduces an error to its class and whether trying again can
# help. The patterns are Exchange Online's errors as documented and seen; an
# error none of them matches is unknown and transient.
function Get-FailureClass($ErrorRecord) {
    $parts = [System.Collections.Generic.List[string]]::new()
    $exception = $ErrorRecord.Exception
    while ($null -ne $exception) {
        $parts.Add($exception.GetType().FullName)
        $parts.Add([string] $exception.Message)
        $exception = $exception.InnerException
    }
    $parts.Add([string] $ErrorRecord.FullyQualifiedErrorId)
    $parts.Add([string] $ErrorRecord.CategoryInfo.Reason)
    $text = $parts -join ' | '
    switch -Regex ($text) {
        'ParameterBindingException|A parameter cannot be found that matches' { return 'parameter_not_found', $true }
        'CommandNotFoundException|is not recognized as (a|the) name of a cmdlet' { return 'command_not_found', $true }
        'ProxyAddressExists|is already being used by the proxy addresses|already being used by' { return 'address_in_use', $true }
        'write scope|WriteScope|out of the current user|isn''t within your|not within your|AccessDenied|Access is denied|access denied|isn''t authorized|not authorized to|insufficient (access|permission)' { return 'forbidden', $true }
        'ManagementObjectNotFound|couldn''t be found|could not be found|couldn''t find object|wasn''t found' { return 'mailbox_not_found', $true }
        'accepted domain|InvalidSmtpAddress|not a valid SMTP address|isn''t a valid SMTP|invalid SMTP|ProxyAddressPrefix|proxy address .* (is invalid|isn''t valid)' { return 'invalid_alias', $true }
        'throttl|MicroDelay|TooManyRequests|\b429\b|ServerBusy|budget' { return 'throttled', $false }
        'AADSTS|Unauthorized|\b401\b|token|authenticat' { return 'auth', $false }
        'timed out|timeout|network|socket|connection|Unable to connect|No such host|\b50[234]\b|ServiceUnavailable|BadGateway' { return 'network', $false }
    }
    return 'unknown', $false
}

function Fail([string] $Class, [bool] $Permanent) {
    return @{ ok = $false; class = $Class; permanent = $Permanent }
}

# The mailbox's primary address and every SMTP address (prefix kept).
function Get-Addresses([string] $Identity) {
    $m = Get-Mailbox -Identity $Identity -ErrorAction Stop
    return @{
        primary   = [string] $m.PrimarySmtpAddress
        addresses = @($m.EmailAddresses | ForEach-Object { [string] $_ } | Where-Object { $_ -like 'smtp:*' })
    }
}

function Test-Alias($State, [string] $Alias) {
    foreach ($a in $State.addresses) {
        if ($a -ieq "smtp:$Alias") { return $true }
    }
    return $false
}

function Invoke-Request($Request, [string] $Mailbox) {
    $alias = [string] $Request.alias
    switch ([string] $Request.op) {
        'add' {
            $before = Get-Addresses $Mailbox
            if (Test-Alias $before $alias) { return @{ ok = $true; already = $true } }
            Set-Mailbox -Identity $Mailbox -EmailAddresses @{ add = "smtp:$alias" } -ErrorAction Stop | Out-Null
            $after = Get-Addresses $Mailbox
            if ($after.primary -ine $before.primary) { return Fail 'primary_changed' $true }
            if (-not (Test-Alias $after $alias)) { return Fail 'postcondition' $false }
            return @{ ok = $true; already = $false }
        }
        'remove' {
            $before = Get-Addresses $Mailbox
            if ($before.primary -ieq $alias) { return Fail 'primary_address' $true }
            if (-not (Test-Alias $before $alias)) { return @{ ok = $true; already = $true } }
            Set-Mailbox -Identity $Mailbox -EmailAddresses @{ remove = "smtp:$alias" } -ErrorAction Stop | Out-Null
            $after = Get-Addresses $Mailbox
            if ($after.primary -ine $before.primary) { return Fail 'primary_changed' $true }
            if (Test-Alias $after $alias) { return Fail 'postcondition' $false }
            return @{ ok = $true; already = $false }
        }
        'has' {
            return @{ ok = $true; present = (Test-Alias (Get-Addresses $Mailbox) $alias) }
        }
        'read' {
            Get-Mailbox -Identity $Mailbox -ErrorAction Stop | Out-Null
            return @{ ok = $true }
        }
        'probe_other_write' {
            # A write that changes nothing (the mailbox's own primary address
            # added again): refused when the role's write scope holds.
            $target = [string] $Request.target
            $state = Get-Addresses $target
            $own = $state.addresses | Where-Object { $_ -cmatch '^SMTP:' } | Select-Object -First 1
            if ($null -eq $own) { $own = 'SMTP:' + $state.primary }
            Set-Mailbox -Identity $target -EmailAddresses @{ add = $own } -ErrorAction Stop | Out-Null
            return @{ ok = $true }
        }
        'probe_param' {
            # A parameter the role does not allow, with its own value.
            $m = Get-Mailbox -Identity $Mailbox -ErrorAction Stop
            Set-Mailbox -Identity $Mailbox -DisplayName ([string] $m.DisplayName) -ErrorAction Stop | Out-Null
            return @{ ok = $true }
        }
    }
    return Fail 'protocol' $true
}

# The session.
$line = [Console]::In.ReadLine()
if ($null -eq $line) { exit 1 }
try {
    $session = $line | ConvertFrom-Json
} catch {
    Send-Line @{ ready = $false; class = 'protocol'; permanent = $true }
    exit 1
}
$line = $null
$mailbox = [string] $session.mailbox

try {
    Import-Module ExchangeOnlineManagement -ErrorAction Stop
} catch {
    Send-Line @{ ready = $false; class = 'module'; permanent = $true }
    exit 1
}

try {
    # The PEM pair, through PKCS #12, into an ephemeral key set: nothing is
    # written to disk. (macOS has no ephemeral key set: there, for a local
    # test alone, the PEM pair is used as it is.)
    $pem = [System.Security.Cryptography.X509Certificates.X509Certificate2]::CreateFromPem([string] $session.certificate, [string] $session.key)
    if ($IsMacOS) {
        $certificate = $pem
    } else {
        $flags = [System.Security.Cryptography.X509Certificates.X509KeyStorageFlags]::EphemeralKeySet
        $pfx = $pem.Export([System.Security.Cryptography.X509Certificates.X509ContentType]::Pkcs12)
        $pem.Dispose()
        if ('System.Security.Cryptography.X509Certificates.X509CertificateLoader' -as [type]) {
            $certificate = [System.Security.Cryptography.X509Certificates.X509CertificateLoader]::LoadPkcs12($pfx, $null, $flags)
        } else {
            $certificate = [System.Security.Cryptography.X509Certificates.X509Certificate2]::new($pfx, [string] $null, $flags)
        }
        [Array]::Clear($pfx, 0, $pfx.Length)
    }
} catch {
    Send-Line @{ ready = $false; class = 'certificate'; permanent = $true }
    exit 1
}
$session.certificate = $null
$session.key = $null

try {
    Connect-ExchangeOnline -Certificate $certificate -AppId ([string] $session.app_id) -Organization ([string] $session.organization) `
        -CommandName Get-Mailbox, Set-Mailbox -ShowBanner:$false -SkipLoadingFormatData -ErrorAction Stop | Out-Null
} catch {
    $class, $permanent = Get-FailureClass $_
    Send-Line @{ ready = $false; class = $class; permanent = $permanent }
    exit 1
}
Send-Line @{ ready = $true }

# The requests, one at a time, until stdin closes.
while ($null -ne ($line = [Console]::In.ReadLine())) {
    try {
        $request = $line | ConvertFrom-Json
    } catch {
        continue
    }
    try {
        $answer = Invoke-Request $request $mailbox
    } catch {
        $class, $permanent = Get-FailureClass $_
        $answer = Fail $class $permanent
    }
    $answer.id = [string] $request.id
    Send-Line $answer
}
Disconnect-ExchangeOnline -Confirm:$false -ErrorAction SilentlyContinue | Out-Null
