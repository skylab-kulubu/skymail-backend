# A stand-in for ExchangeOnlineManagement in the tests of exchange.ps1
# (internal/exchangeworker, TestExchangeScript): the three cmdlets the worker
# is given, over an in-memory tenant, failing the way Exchange Online does.
# Its errors quote addresses on purpose: none may reach the worker's lines.
#   alias local part   inuse*     the proxy address is another recipient's
#                      throttle*  throttled
#                      slow*      takes 3 s
#                      die*       pwsh exits
#   other domain       not an accepted domain
#   AppId bad-app      AADSTS700016

$script:Connected = $false
$script:Mailboxes = @{
    'info@yildizskylab.com'  = @{ DisplayName = 'Info'; Addresses = [System.Collections.Generic.List[string]]@('SMTP:info@yildizskylab.com', 'SPO:SPO_0000') }
    'other@yildizskylab.com' = @{ DisplayName = 'Other'; Addresses = [System.Collections.Generic.List[string]]@('SMTP:other@yildizskylab.com') }
}
$script:WriteScope = @('info@yildizskylab.com')

function Connect-ExchangeOnline {
    [CmdletBinding()]
    param(
        [System.Security.Cryptography.X509Certificates.X509Certificate2] $Certificate,
        [string] $AppId,
        [string] $Organization,
        [string[]] $CommandName,
        [switch] $ShowBanner,
        [switch] $SkipLoadingFormatData
    )
    if ($AppId -eq 'bad-app') { throw "AADSTS700016: Application with identifier '$AppId' was not found in the directory '$Organization'." }
    if ($null -eq $Certificate -or -not $Certificate.HasPrivateKey) { throw 'The certificate has no private key.' }
    $script:Connected = $true
}

function Disconnect-ExchangeOnline {
    [CmdletBinding()]
    param([switch] $Confirm)
    $script:Connected = $false
}

function Find-Mailbox([string] $Identity) {
    if (-not $script:Connected) { throw 'Unauthorized: run Connect-ExchangeOnline first.' }
    $m = $script:Mailboxes[$Identity.ToLowerInvariant()]
    if ($null -eq $m) { throw "The operation couldn't be performed because object '$Identity' couldn't be found on 'AM0PR01A001DC01.EURPRD01.PROD.OUTLOOK.COM'." }
    return $m
}

function Get-Mailbox {
    [CmdletBinding()]
    param([string] $Identity)
    $m = Find-Mailbox $Identity
    $primary = ($m.Addresses | Where-Object { $_ -cmatch '^SMTP:' } | Select-Object -First 1).Substring(5)
    return [pscustomobject]@{ DisplayName = $m.DisplayName; PrimarySmtpAddress = $primary; EmailAddresses = @($m.Addresses) }
}

function Set-Mailbox {
    [CmdletBinding()]
    param([string] $Identity, [hashtable] $EmailAddresses)
    $m = Find-Mailbox $Identity
    if ($script:WriteScope -notcontains $Identity.ToLowerInvariant()) {
        throw "The operation on mailbox `"$Identity`" failed because it's out of the current user's write scope."
    }
    foreach ($entry in @($EmailAddresses['add'])) {
        if ($null -eq $entry) { continue }
        $address = $entry -replace '^(?i)smtp:', ''
        $local, $domain = $address -split '@', 2
        if ($domain -ne 'yildizskylab.com') { throw "The domain `"$domain`" of the proxy address `"$entry`" isn't an accepted domain for your organization." }
        if ($local -like 'inuse*') { throw "The proxy address `"SMTP:$address`" is already being used by the proxy addresses or LegacyExchangeDN of `"someone@yildizskylab.com`". Please choose another proxy address." }
        if ($local -like 'throttle*') { throw "Server is busy: the request for $address was throttled (MicroDelay)." }
        if ($local -like 'slow*') { Start-Sleep -Seconds 3 }
        if ($local -like 'die*') { [Environment]::Exit(3) }
        if (-not ($m.Addresses | Where-Object { $_ -ieq "smtp:$address" })) { $m.Addresses.Add("smtp:$address") }
    }
    foreach ($entry in @($EmailAddresses['remove'])) {
        if ($null -eq $entry) { continue }
        $address = $entry -replace '^(?i)smtp:', ''
        $found = $m.Addresses | Where-Object { $_ -ieq "smtp:$address" } | Select-Object -First 1
        if ($found) { [void] $m.Addresses.Remove($found) }
    }
}

Export-ModuleMember -Function Connect-ExchangeOnline, Disconnect-ExchangeOnline, Get-Mailbox, Set-Mailbox
