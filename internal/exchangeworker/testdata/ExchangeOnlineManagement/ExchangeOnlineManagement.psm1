# A stand-in for ExchangeOnlineManagement in the tests of exchange.ps1
# (internal/exchangeworker, TestExchangeScript): what the worker's role has
# (Set-Mailbox -Identity -EmailAddresses; no Get-Mailbox), over an in-memory
# tenant, failing and warning the way Exchange Online does: an address added
# that is there, or taken off that is not, changes nothing and says so.
# Its errors quote addresses on purpose: none may reach the worker's lines.
#   alias local part   inuse*     the proxy address is another recipient's
#                      throttle*  throttled
#                      slow*      takes 3 s
#                      die*       pwsh exits
#   other domain       not an accepted domain
#   AppId bad-app      AADSTS700016
#   skymail-prova-dddd*  adding it again fails (an Exchange that is not idempotent)
#   skymail-prova-eeee*  a change that changes nothing says nothing (no warning)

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

function Set-Mailbox {
    [CmdletBinding()]
    param([string] $Identity, [hashtable] $EmailAddresses)
    $m = Find-Mailbox $Identity
    $script:Changed = $false
    $script:Quiet = $false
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
        if ($m.Addresses | Where-Object { $_ -ieq "smtp:$address" }) {
            if ($local -like 'skymail-prova-dddd*') { throw "The proxy address `"SMTP:$address`" is already being used by the proxy addresses or LegacyExchangeDN. Please choose another proxy address." }
            $script:Changed = $false
        } else { $m.Addresses.Add("smtp:$address"); $script:Changed = $true }
        if ($local -like 'skymail-prova-eeee*') { $script:Quiet = $true }
    }
    foreach ($entry in @($EmailAddresses['remove'])) {
        if ($null -eq $entry) { continue }
        $address = $entry -replace '^(?i)smtp:', ''
        if ($address -like 'skymail-prova-eeee*') { $script:Quiet = $true }
        $found = $m.Addresses | Where-Object { $_ -ieq "smtp:$address" } | Select-Object -First 1
        if ($found -cmatch '^SMTP:') { throw "The primary SMTP address `"$found`" can't be removed." }
        if ($found) { [void] $m.Addresses.Remove($found); $script:Changed = $true } else { $script:Changed = $false }
    }
    if (-not $script:Changed -and -not $script:Quiet) {
        Write-Warning "The command completed successfully but no settings of '$($m.DisplayName)' have been modified."
    }
}

Export-ModuleMember -Function Connect-ExchangeOnline, Disconnect-ExchangeOnline, Set-Mailbox
