#Requires -Version 5.1
<#
Piik 分享端 NAT6 一键检测（Windows PowerShell 5.1，无需 Python）
- 收集本机 IPv6 地址、默认路由、DNS、VPN 适配器与防火墙
- 判断 App/浏览器可能使用的地址、是否临时地址、默认路由是否被 TUN 抢走
- 对站点自建 STUN（IPv6/IPv4）与 Cloudflare 做 Binding 测试
- 检查映射是否等于本机地址、端口是否保持、同一 socket 多目的地映射是否一致
- 打开浏览器 WebRTC 候选测试页，确认分享端浏览器能否发出 IPv6 候选
用法：run-check.bat 双击，或 powershell -NoProfile -ExecutionPolicy Bypass -File check.ps1
站点地址写在同目录的 site.local（SiteIPv6=... 与 SiteIPv4=... 两行，不进 Git），或用 -SiteIPv6/-SiteIPv4 传入
#>
[CmdletBinding()]
param(
    [switch]$NoBrowser,
    [string]$OutputDir,
    [string]$SiteIPv6,
    [string]$SiteIPv4
)

$ErrorActionPreference = 'Stop'
try { [Console]::OutputEncoding = [System.Text.Encoding]::UTF8 } catch { }

$siteFile = Join-Path $PSScriptRoot 'site.local'
if ((-not $SiteIPv6 -or -not $SiteIPv4) -and (Test-Path -LiteralPath $siteFile)) {
    $site = ConvertFrom-StringData ([IO.File]::ReadAllText($siteFile))
    if (-not $SiteIPv6) { $SiteIPv6 = $site.SiteIPv6 }
    if (-not $SiteIPv4) { $SiteIPv4 = $site.SiteIPv4 }
}
if (-not $SiteIPv6 -or -not $SiteIPv4) {
    throw '缺少站点地址：在本目录的 site.local 里写 SiteIPv6=<地址> 和 SiteIPv4=<地址> 两行，或用 -SiteIPv6/-SiteIPv4 传入。'
}
$SitePort = 3478
$StunTimeoutMs = 2000
$CloudflareHost = 'stun.cloudflare.com'

$script:Lines = New-Object System.Collections.Generic.List[string]
function Add-Line {
    param([string]$Text = '')
    $script:Lines.Add($Text)
}
function Add-Section {
    param([string]$Title)
    Add-Line ''
    Add-Line ('== ' + $Title + ' ==')
}

function Format-Mapping {
    param($Mapping)
    if ($null -eq $Mapping) { return '(无)' }
    return ($Mapping.Address + ':' + $Mapping.Port + ' [' + $Mapping.Family + ']')
}

function New-StunRequest {
    param([byte[]]$TransactionId)
    $buffer = New-Object 'byte[]' 20
    $buffer[0] = 0; $buffer[1] = 1
    $buffer[2] = 0; $buffer[3] = 0
    $buffer[4] = 0x21; $buffer[5] = 0x12; $buffer[6] = 0xA4; $buffer[7] = 0x42
    [Array]::Copy($TransactionId, 0, $buffer, 8, 12)
    return ,$buffer
}

function Read-UInt16 {
    param([byte[]]$Buffer, [int]$Offset)
    return (([int]$Buffer[$Offset] -shl 8) -bor [int]$Buffer[$Offset + 1])
}

function Get-StunMapped {
    param([byte[]]$Buffer, [int]$Length, [byte[]]$TransactionId)
    if ($Length -lt 20) { return $null }
    # Binding Success Response 0x0101
    if ([int]$Buffer[0] -ne 1 -or [int]$Buffer[1] -ne 1) { return $null }
    $messageLength = Read-UInt16 $Buffer 2
    $offset = 20
    $end = [Math]::Min(20 + $messageLength, $Length)
    while ($offset + 4 -le $end) {
        $type = Read-UInt16 $Buffer $offset
        $attributeLength = Read-UInt16 $Buffer ($offset + 2)
        $value = $offset + 4
        if ($value + $attributeLength -gt $end) { break }
        if (($type -eq 0x0020 -or $type -eq 0x0001) -and $attributeLength -ge 8) {
            $family = [int]$Buffer[$value + 1]
            if ($family -eq 1) {
                $port = Read-UInt16 $Buffer ($value + 2)
                if ($type -eq 0x0020) { $port = $port -bxor 0x2112 }
                $ipBytes = New-Object 'byte[]' 4
                for ($i = 0; $i -lt 4; $i++) {
                    $byte = [int]$Buffer[$value + 4 + $i]
                    if ($type -eq 0x0020) {
                        $mask = @(0x21, 0x12, 0xA4, 0x42)
                        $byte = $byte -bxor [int]$mask[$i]
                    }
                    $ipBytes[$i] = [byte]$byte
                }
                return [pscustomobject]@{ Address = ([System.Net.IPAddress]::new($ipBytes)).ToString(); Port = $port; Family = 'v4' }
            }
            if ($family -eq 2 -and $attributeLength -ge 20) {
                $port = Read-UInt16 $Buffer ($value + 2)
                if ($type -eq 0x0020) { $port = $port -bxor 0x2112 }
                $mask = New-Object 'byte[]' 16
                $mask[0] = 0x21; $mask[1] = 0x12; $mask[2] = 0xA4; $mask[3] = 0x42
                [Array]::Copy($TransactionId, 0, $mask, 4, 12)
                $ipBytes = New-Object 'byte[]' 16
                for ($i = 0; $i -lt 16; $i++) {
                    $byte = [int]$Buffer[$value + 4 + $i]
                    if ($type -eq 0x0020) { $byte = $byte -bxor [int]$mask[$i] }
                    $ipBytes[$i] = [byte]$byte
                }
                return [pscustomobject]@{ Address = ([System.Net.IPAddress]::new($ipBytes)).ToString(); Port = $port; Family = 'v6' }
            }
        }
        $padding = (4 - ($attributeLength % 4)) % 4
        $offset = $value + $attributeLength + $padding
    }
    return $null
}

function New-StunSocket {
    param([System.Net.IPAddress]$LocalAddress)
    $family = [System.Net.Sockets.AddressFamily]::InterNetwork
    if ($LocalAddress.AddressFamily -eq [System.Net.Sockets.AddressFamily]::InterNetworkV6) {
        $family = [System.Net.Sockets.AddressFamily]::InterNetworkV6
    }
    $socket = New-Object System.Net.Sockets.Socket($family, [System.Net.Sockets.SocketType]::Dgram, [System.Net.Sockets.ProtocolType]::Udp)
    $socket.Bind((New-Object System.Net.IPEndPoint($LocalAddress, 0)))
    return $socket
}

function Invoke-StunProbe {
    param(
        [System.Net.Sockets.Socket]$Socket,
        [System.Net.IPEndPoint]$Destination,
        [int]$Timeout = 2000
    )
    $transactionId = New-Object 'byte[]' 12
    [System.Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($transactionId)
    $request = New-StunRequest $transactionId
    $Socket.ReceiveTimeout = $Timeout
    $buffer = New-Object 'byte[]' 1500
    $remote = [System.Net.IPEndPoint]::new([System.Net.IPAddress]::IPv6Any, 0)
    if ($Destination.AddressFamily -eq [System.Net.Sockets.AddressFamily]::InterNetwork) {
        $remote = [System.Net.IPEndPoint]::new([System.Net.IPAddress]::Any, 0)
    }
    $localAddress = $Socket.LocalEndPoint.Address.ToString()
    $localPort = $Socket.LocalEndPoint.Port
    $watch = [System.Diagnostics.Stopwatch]::StartNew()
    try {
        [void]$Socket.SendTo($request, $Destination)
        $count = $Socket.ReceiveFrom($buffer, [ref]$remote)
        $watch.Stop()
        $mapped = Get-StunMapped -Buffer $buffer -Length $count -TransactionId $transactionId
        if ($null -eq $mapped) {
            return [pscustomobject]@{
                Ok = $false; LocalAddress = $localAddress; LocalPort = $localPort
                Mapped = $null; RttMs = [Math]::Round($watch.Elapsed.TotalMilliseconds); Error = '响应无法解析'
            }
        }
        return [pscustomobject]@{
            Ok = $true; LocalAddress = $localAddress; LocalPort = $localPort
            Mapped = $mapped; RttMs = [Math]::Round($watch.Elapsed.TotalMilliseconds); Error = $null
        }
    } catch {
        $watch.Stop()
        return [pscustomobject]@{
            Ok = $false; LocalAddress = $localAddress; LocalPort = $localPort
            Mapped = $null; RttMs = -1; Error = $_.Exception.Message
        }
    }
}

function Test-TcpConnect {
    param([string]$Address, [int]$Port, [int]$Timeout = 3000)
    $client = New-Object System.Net.Sockets.TcpClient
    try {
        $task = $client.ConnectAsync($Address, $Port)
        if (-not $task.Wait($Timeout)) { return $false }
        return $client.Connected
    } catch {
        return $false
    } finally {
        $client.Close()
    }
}

function Test-VpnAdapter {
    param([string]$Name, [string]$Description)
    $pattern = '(?i)tun|tap|wireguard|wintun|clash|mihomo|v2ray|sing-box|openvpn|tailscale|zerotier|quantumult|surge|meta'
    return ($Name -match $pattern) -or ($Description -match $pattern)
}

function Get-CloudflareAddresses {
    $result = @{ V6 = $null; V4 = $null }
    try {
        $addresses = [System.Net.Dns]::GetHostAddresses($CloudflareHost)
        foreach ($address in $addresses) {
            if ($null -eq $result.V4 -and $address.AddressFamily -eq [System.Net.Sockets.AddressFamily]::InterNetwork) {
                $result.V4 = $address
            }
            if ($null -eq $result.V6 -and $address.AddressFamily -eq [System.Net.Sockets.AddressFamily]::InterNetworkV6) {
                $result.V6 = $address
            }
        }
    } catch { }
    return $result
}

# ---------------------------------------------------------------- report start
$started = Get-Date
Add-Line 'Piik 分享端 NAT6 检测报告'
Add-Line ('生成时间：' + $started.ToString('yyyy-MM-dd HH:mm:ss'))
Add-Line ('计算机：' + $env:COMPUTERNAME + '    用户：' + $env:USERNAME)
Add-Line '说明：本报告只用于判断这台电脑/网络能否使用 IPv6 P2P，不上传任何文件。'

Add-Section '系统'
Add-Line ('PowerShell：' + $PSVersionTable.PSVersion.ToString())
try {
    $os = Get-CimInstance Win32_OperatingSystem -ErrorAction Stop
    Add-Line ('系统：' + $os.Caption + ' ' + $os.Version)
} catch {
    Add-Line '系统：读取失败'
}

# IPv6 / IPv4 addresses
$ipv6Addresses = @()
$ipv4Addresses = @()
try {
    $ipv6Addresses = @(Get-NetIPAddress -AddressFamily IPv6 -ErrorAction Stop |
        Where-Object { $_.IPAddress -ne '::1' -and $_.IPAddress -notlike 'fe80*' -and $_.AddressState -ne 'Deprecated' -and -not $_.SkipAsSource } |
        Sort-Object InterfaceAlias, IPAddress |
        Select-Object -First 6)
} catch { }
try {
    $ipv4Addresses = @(Get-NetIPAddress -AddressFamily IPv4 -ErrorAction Stop |
        Where-Object { $_.IPAddress -ne '127.0.0.1' -and $_.IPAddress -notlike '169.254.*' } |
        Sort-Object InterfaceAlias, IPAddress |
        Select-Object -First 4)
} catch { }

Add-Section '本机 IPv6 地址'
if ($ipv6Addresses.Count -eq 0) {
    Add-Line '没有可用的全局或 ULA IPv6 地址。'
} else {
    foreach ($address in $ipv6Addresses) {
        $lifetime = ''
        try { $lifetime = '  valid=' + $address.ValidLifetime.ToString() + ' preferred=' + $address.PreferredLifetime.ToString() } catch { }
        Add-Line ($address.InterfaceAlias + '  ' + $address.IPAddress + '/' + $address.PrefixLength +
            '  origin=' + $address.PrefixOrigin + '/' + $address.SuffixOrigin + '  state=' + $address.AddressState + $lifetime)
    }
}

Add-Section 'IPv6 默认路由'
$defaultRoutes = @()
try {
    $defaultRoutes = @(Get-NetRoute -AddressFamily IPv6 -DestinationPrefix '::/0' -ErrorAction Stop |
        Sort-Object RouteMetric)
} catch { }
if ($defaultRoutes.Count -eq 0) {
    Add-Line '没有 IPv6 默认路由。'
} else {
    foreach ($route in $defaultRoutes) {
        Add-Line ('via ' + $route.NextHop + '  if=' + $route.InterfaceAlias + '  metric=' + $route.RouteMetric)
    }
}

Add-Section 'DNS（IPv6 服务器）'
try {
    $dns = Get-DnsClientServerAddress -AddressFamily IPv6 -ErrorAction Stop
    $dnsServers = @()
    foreach ($entry in $dns) {
        foreach ($server in $entry.ServerAddresses) {
            if ($server -and $dnsServers -notcontains $server) { $dnsServers += $server }
        }
    }
    if ($dnsServers.Count -eq 0) { Add-Line '没有配置 IPv6 DNS（系统可能使用 IPv4 DNS 或运营商 DNS）。' }
    else { Add-Line ($dnsServers -join ', ') }
} catch {
    Add-Line '读取失败。'
}

Add-Section '网络适配器（重点看是否启用了 VPN/代理 TUN）'
$adapterDescriptions = @{}
try {
    $allAdapters = Get-NetAdapter -ErrorAction Stop
    foreach ($adapter in $allAdapters) {
        $adapterDescriptions[$adapter.Name] = $adapter.InterfaceDescription
    }
    $adapters = $allAdapters | Where-Object { $_.Status -eq 'Up' }
    foreach ($adapter in $adapters) {
        $flag = ''
        if (Test-VpnAdapter $adapter.Name $adapter.InterfaceDescription) { $flag = '  <== 可能是 VPN/代理适配器（结论以普通接口为准）' }
        Add-Line ($adapter.Name + '  ' + $adapter.InterfaceDescription + '  ' + $adapter.LinkSpeed + $flag)
    }
} catch {
    Add-Line '读取失败。'
}

Add-Section '分享端地址与默认路由检查'
$physicalV6 = @()
foreach ($entry in $ipv6Addresses) {
    $description = ''
    if ($adapterDescriptions.ContainsKey($entry.InterfaceAlias)) { $description = $adapterDescriptions[$entry.InterfaceAlias] }
    if (-not (Test-VpnAdapter $entry.InterfaceAlias $description)) { $physicalV6 += $entry }
}
$physicalV6 = @($physicalV6 | Sort-Object IPAddress)
if ($physicalV6.Count -eq 0) {
    Add-Line '没有普通接口上的 IPv6 地址（只有 VPN/TUN 或没有 IPv6）。'
} else {
    Add-Line '普通接口候选地址（App 会按 A1 规则从中选一个：优先全局/ULA，按地址字符串排序）：'
    foreach ($entry in $physicalV6) {
        $addressNote = '稳定地址'
        if ($entry.SuffixOrigin -eq 'Random') { $addressNote = '可能是临时/privacy 地址（会轮换）' }
        elseif ($entry.SuffixOrigin -eq 'Dhcp') { $addressNote = 'DHCP 下发（注意租期）' }
        Add-Line ('  ' + $entry.InterfaceAlias + ' ' + $entry.IPAddress + '  origin=' + $entry.PrefixOrigin + '/' + $entry.SuffixOrigin + '  ' + $addressNote)
    }
}
$defaultViaVpn = $false
foreach ($route in $defaultRoutes) {
    $description = ''
    if ($adapterDescriptions.ContainsKey($route.InterfaceAlias)) { $description = $adapterDescriptions[$route.InterfaceAlias] }
    if (Test-VpnAdapter $route.InterfaceAlias $description) { $defaultViaVpn = $true }
}
Add-Line ('IPv6 默认路由是否经过代理/VPN：' + $defaultViaVpn)
if ($defaultViaVpn) {
    Add-Line '提示：浏览器可能优先走 TUN/VPN 的 IPv6；分享端应关闭代理，或让 Piik 走物理网卡。'
}

Add-Section '防火墙配置'
try {
    $firewallProfiles = Get-NetFirewallProfile -ErrorAction Stop
    foreach ($firewallProfile in $firewallProfiles) {
        Add-Line ($firewallProfile.Name + '  enabled=' + $firewallProfile.Enabled + '  inbound=' + $firewallProfile.DefaultInboundAction + '  outbound=' + $firewallProfile.DefaultOutboundAction)
    }
} catch {
    Add-Line '读取失败。'
}

Add-Section 'TCP 连通性（仅参考，P2P 走 UDP）'
Add-Line ('站点 IPv6 ' + $SiteIPv6 + ':443  ' + (Test-TcpConnect -Address $SiteIPv6 -Port 443) + '（站点 443 可能只开 IPv4，不影响 STUN/UDP）')
Add-Line ('站点 IPv4 ' + $SiteIPv4 + ':443  ' + (Test-TcpConnect -Address $SiteIPv4 -Port 443))

# ---------------------------------------------------------------- STUN targets
$cloudflare = Get-CloudflareAddresses
Add-Section 'STUN 目标解析'
Add-Line ('站点 IPv6：[' + $SiteIPv6 + ']:' + $SitePort)
Add-Line ('站点 IPv4：' + $SiteIPv4 + ':' + $SitePort + '（预测辅助 3479/3480）')
if ($null -ne $cloudflare.V6) { Add-Line ('Cloudflare IPv6：[' + $cloudflare.V6.ToString() + ']:' + $SitePort) }
else { Add-Line 'Cloudflare IPv6：没有 AAAA（本机 DNS 可能被过滤）' }
if ($null -ne $cloudflare.V4) { Add-Line ('Cloudflare IPv4：' + $cloudflare.V4.ToString() + ':' + $SitePort) }

$siteV6 = [System.Net.IPAddress]::Parse($SiteIPv6)
$siteV4 = [System.Net.IPAddress]::Parse($SiteIPv4)
$siteV6Target = [System.Net.IPEndPoint]::new($siteV6, $SitePort)
$siteV4Target = [System.Net.IPEndPoint]::new($siteV4, $SitePort)
$siteV4Target2 = [System.Net.IPEndPoint]::new($siteV4, $SitePort + 1)
$cloudflareV6Target = $null
if ($null -ne $cloudflare.V6) { $cloudflareV6Target = [System.Net.IPEndPoint]::new($cloudflare.V6, $SitePort) }
$cloudflareV4Target = $null
if ($null -ne $cloudflare.V4) { $cloudflareV4Target = [System.Net.IPEndPoint]::new($cloudflare.V4, $SitePort) }

$v6Results = New-Object System.Collections.Generic.List[object]
$v6EimEqual = 0
$v6EimTotal = 0
$v6PortPreserved = 0
$v6SiteOk = 0

Add-Section 'IPv6 STUN 测试（每个本机 IPv6 地址各用一个 socket）'
if ($ipv6Addresses.Count -eq 0) {
    Add-Line '跳过：没有可用 IPv6 地址。'
} else {
    foreach ($entry in $ipv6Addresses) {
        $localAddress = $null
        try { $localAddress = [System.Net.IPAddress]::Parse($entry.IPAddress) } catch { continue }
        $adapterDescription = ''
        if ($adapterDescriptions.ContainsKey($entry.InterfaceAlias)) { $adapterDescription = $adapterDescriptions[$entry.InterfaceAlias] }
        $isVpn = Test-VpnAdapter $entry.InterfaceAlias $adapterDescription
        Write-Host ('正在测试 IPv6 ' + $entry.IPAddress + ' ...')
        $socket = $null
        try {
            $socket = New-StunSocket -LocalAddress $localAddress
            $probe = Invoke-StunProbe -Socket $socket -Destination $siteV6Target -Timeout $StunTimeoutMs
            $line = $entry.InterfaceAlias + '  ' + $entry.IPAddress + ' -> 站点 '
            if ($isVpn) { $line += '[代理/VPN 接口] ' }
            if ($probe.Ok) {
                $v6SiteOk++
                $mapped = $probe.Mapped
                $isNative = ($mapped.Address -eq $entry.IPAddress)
                $preserved = ($mapped.Port -eq $probe.LocalPort)
                if ($preserved) { $v6PortPreserved++ }
                $line += ('映射 ' + (Format-Mapping $mapped) + '  本地端口=' + $probe.LocalPort +
                    '  端口保持=' + $preserved + '  映射等于本机=' + $isNative + '  RTT=' + $probe.RttMs + 'ms')
                # 同一 socket 再查 Cloudflare，判断 EIM
                $eimSame = $null
                if ($null -ne $cloudflareV6Target) {
                    $second = Invoke-StunProbe -Socket $socket -Destination $cloudflareV6Target -Timeout $StunTimeoutMs
                    if ($second.Ok) {
                        $v6EimTotal++
                        $eimSame = (($second.Mapped.Address -eq $mapped.Address) -and ($second.Mapped.Port -eq $mapped.Port))
                        if ($eimSame) { $v6EimEqual++ }
                        $line += ('；同 socket 到 Cloudflare 映射 ' + (Format-Mapping $second.Mapped) + '  一致=' + $eimSame)
                    } else {
                        $line += '；同 socket 到 Cloudflare 失败（无响应/被拦截）'
                    }
                }
                $v6Results.Add([pscustomobject]@{
                    Probe = $probe; Local = $entry; Native = $isNative; Preserved = $preserved
                    Vpn = $isVpn; Eim = $eimSame
                })
            } else {
                $line += ('失败：' + $probe.Error)
            }
            Add-Line $line
        } catch {
            Add-Line ($entry.InterfaceAlias + '  ' + $entry.IPAddress + ' 测试异常：' + $_.Exception.Message)
        } finally {
            if ($null -ne $socket) { $socket.Close() }
        }
    }
}

Add-Section 'IPv4 STUN 测试'
$v4Results = New-Object System.Collections.Generic.List[object]
if ($ipv4Addresses.Count -eq 0) {
    Add-Line '跳过：没有可用 IPv4 地址。'
} else {
    foreach ($entry in $ipv4Addresses) {
        $localAddress = $null
        try { $localAddress = [System.Net.IPAddress]::Parse($entry.IPAddress) } catch { continue }
        $socket = $null
        try {
            $socket = New-StunSocket -LocalAddress $localAddress
            $probe = Invoke-StunProbe -Socket $socket -Destination $siteV4Target -Timeout $StunTimeoutMs
            if ($probe.Ok) {
                $mapped = $probe.Mapped
                $line = ($entry.InterfaceAlias + '  ' + $entry.IPAddress + ' -> 站点 3478 映射 ' + (Format-Mapping $mapped) +
                    '  本地端口=' + $probe.LocalPort + '  端口保持=' + ($mapped.Port -eq $probe.LocalPort) + '  RTT=' + $probe.RttMs + 'ms')
                $second = Invoke-StunProbe -Socket $socket -Destination $siteV4Target2 -Timeout $StunTimeoutMs
                if ($second.Ok) {
                    $same = (($second.Mapped.Address -eq $mapped.Address) -and ($second.Mapped.Port -eq $mapped.Port))
                    $line += ('；同 socket 到 3479 映射 ' + (Format-Mapping $second.Mapped) + '  一致=' + $same)
                }
                Add-Line $line
                $v4Results.Add($probe)
            } else {
                Add-Line ($entry.InterfaceAlias + '  ' + $entry.IPAddress + ' -> 站点失败：' + $probe.Error)
            }
        } catch {
            Add-Line ($entry.InterfaceAlias + '  ' + $entry.IPAddress + ' 测试异常：' + $_.Exception.Message)
        } finally {
            if ($null -ne $socket) { $socket.Close() }
        }
    }
    # 同一 socket 查两个不同 IPv4 STUN，用于判断 EIM
    if ($null -ne $cloudflareV4Target -and $ipv4Addresses.Count -gt 0) {
        $localAddress = [System.Net.IPAddress]::Parse($ipv4Addresses[0].IPAddress)
        $socket = $null
        try {
            $socket = New-StunSocket -LocalAddress $localAddress
            $a = Invoke-StunProbe -Socket $socket -Destination $siteV4Target -Timeout $StunTimeoutMs
            $b = Invoke-StunProbe -Socket $socket -Destination $cloudflareV4Target -Timeout $StunTimeoutMs
            if ($a.Ok -and $b.Ok) {
                $same = (($a.Mapped.Address -eq $b.Mapped.Address) -and ($a.Mapped.Port -eq $b.Mapped.Port))
                Add-Line ('同一 socket 到站点与 Cloudflare：' + (Format-Mapping $a.Mapped) + ' / ' + (Format-Mapping $b.Mapped) + '  一致=' + $same)
            }
        } catch { } finally {
            if ($null -ne $socket) { $socket.Close() }
        }
    }
}

# ---------------------------------------------------------------- conclusion
Add-Section '结论（IPv6 P2P 预判）'
$hasV6 = $ipv6Addresses.Count -gt 0
$primaryResults = @($v6Results | Where-Object { -not $_.Vpn })
if ($primaryResults.Count -eq 0) { $primaryResults = @($v6Results) }
$primarySiteOk = $primaryResults.Count
$primaryPreserved = @($primaryResults | Where-Object { $_.Preserved }).Count
$primaryEimTotal = @($primaryResults | Where-Object { $null -ne $_.Eim }).Count
$primaryEimEqual = @($primaryResults | Where-Object { $_.Eim -eq $true }).Count
$vpnSiteOk = $v6SiteOk - $primarySiteOk
$siteV6Reachable = $primarySiteOk -gt 0
$preservedAll = ($primarySiteOk -gt 0 -and $primaryPreserved -eq $primarySiteOk)
$eimAll = ($primaryEimTotal -gt 0 -and $primaryEimEqual -eq $primaryEimTotal)
$nativeAny = (@($primaryResults | Where-Object { $_.Native }).Count -gt 0)

Add-Line ('本机有 IPv6 地址：' + $hasV6)
Add-Line ('普通接口探测成功：' + $primarySiteOk + ' 个；代理/VPN 接口成功：' + $vpnSiteOk + ' 个')
Add-Line ('自建 IPv6 STUN 可达（普通接口）：' + $siteV6Reachable)
if ($primarySiteOk -gt 0) {
    Add-Line ('端口保持（普通接口）：' + $preservedAll + '（' + $primaryPreserved + '/' + $primarySiteOk + '）')
    Add-Line ('同一 socket 多目的地映射一致 EIM（普通接口）：' + $eimAll + '（' + $primaryEimEqual + '/' + $primaryEimTotal + '）')
    Add-Line ('映射等于本机 IPv6（无 NAT66，普通接口）：' + $nativeAny)
}
Add-Line ''
if (-not $hasV6) {
    Add-Line '判断：本机没有可用 IPv6，浏览器不会产生 IPv6 候选，只能走 IPv4 或 SFU/转发。'
} elseif ($v6SiteOk -gt 0 -and -not $siteV6Reachable) {
    Add-Line '判断：只有代理/VPN 接口能到站点 STUN，普通网络接口不行。请关闭代理/VPN 后重测，否则 Piik 可能拿不到真实 IPv6。'
} elseif (-not $siteV6Reachable) {
    Add-Line '判断：有 IPv6 但到站点 IPv6 STUN 不通，可能是本地防火墙、运营商/路由过滤，或站点 IPv6 不可达。'
} elseif (-not $preservedAll -or -not $eimAll) {
    Add-Line '判断：IPv6 可以出网，但 NAT66 的端口保持或端点无关映射不完整，P2P 打洞可能失败（容易落到 SFU/转发）。'
} elseif ($nativeAny) {
    Add-Line '判断：分享端直接持有公网 IPv6（映射等于本机），是最理想的情况；若 P2P 仍失败，检查 Windows/路由器防火墙是否放行入站 UDP。'
} else {
    Add-Line '判断：分享端在 NAT66 后面（映射不等于本机），出站/端口保持/EIM 正常，但路由器是否允许 IPv6 入站无法只靠 STUN 判断。'
    Add-Line '      若观众打洞失败（停在 checking / 走 SFU），按风险 4 把路由器 IPv6 改为 Native/桥接（直接下发公网前缀）后重测，不引入 TURN。'
}
if ($defaultViaVpn) {
    Add-Line '注意：IPv6 默认路由经过代理/VPN，浏览器可能把 TUN 地址当作候选；分享端测试请先关闭代理。'
}
Add-Line ''
Add-Line '浏览器测试：报告生成后会自动打开 ice-test.html。等待 10 秒左右，确认是否出现 IPv6 的 srflx 候选；'
Add-Line '若没有，请把浏览器页面截图或复制的 JSON 一起发回。'
Add-Line '注意：如果开着 Quantumult X/Surge/Clash 等代理或 VPN，浏览器可能看不到 IPv6；需要先关闭再测一次。'

# ---------------------------------------------------------------- write output
if (-not $OutputDir) {
    $desktop = [Environment]::GetFolderPath('Desktop')
    if (-not $desktop) { $desktop = $env:TEMP }
    $OutputDir = Join-Path $desktop ('Piik-NAT6-Report-' + $started.ToString('yyyyMMdd-HHmmss'))
}
New-Item -ItemType Directory -Force -Path $OutputDir | Out-Null

$reportPath = Join-Path $OutputDir 'nat6-report.txt'
$script:Lines | Out-File -FilePath $reportPath -Encoding UTF8

$htmlSource = Join-Path $PSScriptRoot 'ice-test.html'
$htmlTarget = Join-Path $OutputDir 'ice-test.html'
if (Test-Path $htmlSource) {
    # The page ships with Cloudflare only; its copy also gets this Site's STUN.
    $textarea = '<textarea id="urls" spellcheck="false">'
    $siteUrls = 'stun:[' + $SiteIPv6 + ']:' + $SitePort + "`n" + 'stun:' + $SiteIPv4 + ':' + $SitePort + "`n"
    $html = [IO.File]::ReadAllText($htmlSource).Replace($textarea, $textarea + $siteUrls)
    [IO.File]::WriteAllText($htmlTarget, $html)
} else {
    Add-Line '警告：找不到 ice-test.html，浏览器测试跳过。'
}

# Console summary
Write-Host ''
Write-Host '================ 检测完成 ================'
Write-Host ('报告目录：' + $OutputDir)
Write-Host ('报告文件：' + $reportPath)
Write-Host ''
Write-Host '下一步：'
if (Test-Path $htmlTarget) {
    Write-Host '  浏览器会自动打开 WebRTC 候选测试页；等 10 秒看是否出现 IPv6 srflx 候选。'
    Write-Host '  然后把整个报告目录（或截图/复制的 JSON）发给对方。'
    if (-not $NoBrowser) {
        try { Start-Process -FilePath $htmlTarget } catch { Write-Host '  浏览器打开失败，请手动双击 ice-test.html。' }
    }
} else {
    Write-Host '  请把报告目录发给对方。'
}
Write-Host ''
$summaryPath = Join-Path $OutputDir 'summary.txt'
@(
    '本机有 IPv6 地址：' + $hasV6
    '自建 IPv6 STUN 可达：' + $siteV6Reachable
    '端口保持：' + $preservedAll
    'EIM 一致：' + $eimAll
    '映射等于本机 IPv6：' + $nativeAny
) | Out-File -FilePath $summaryPath -Encoding UTF8
