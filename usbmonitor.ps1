# Windows 7 / PowerShell 2.0+. Run from cmd:
#   powershell -NoProfile -ExecutionPolicy Bypass -File usbmonitor.ps1
# Optional: append -IncludePorts to also ask the spooler for port monitors.
# Default: PnP enumeration and read-only registry queries only. No USB I/O.
param([switch]$IncludePorts)
$ErrorActionPreference = 'Stop'

$code = @'
using System;
using System.Collections.Generic;
using System.ComponentModel;
using System.Runtime.InteropServices;

public static class CpsUsbMonitor
{
    [DllImport("cfgmgr32.dll", ExactSpelling=true)]
    static extern uint CM_Get_Device_Interface_List_SizeW(out uint size, ref Guid guid, IntPtr id, uint flags);
    [DllImport("cfgmgr32.dll", ExactSpelling=true, CharSet=CharSet.Unicode)]
    static extern uint CM_Get_Device_Interface_ListW(ref Guid guid, IntPtr id, [Out] char[] buf, uint size, uint flags);
    [DllImport("cfgmgr32.dll", ExactSpelling=true, CharSet=CharSet.Unicode)]
    static extern uint CM_Open_Device_Interface_KeyW(string path, uint access, uint disposition, out IntPtr key, uint flags);
    [DllImport("advapi32.dll", ExactSpelling=true, CharSet=CharSet.Unicode)]
    static extern int RegQueryValueExW(IntPtr key, string name, IntPtr reserved, out uint type, out uint value, ref uint bytes);
    [DllImport("advapi32.dll")]
    static extern int RegCloseKey(IntPtr key);

    public static string[] Present()
    {
        Guid guid = new Guid("28d78fad-5a12-11d1-ae5b-0000f803a8c2");
        for (int i = 0; i < 4; i++) {
            uint size;
            // Win7 needs a NULL device ID. Flags 0 requests present interfaces.
            uint rc = CM_Get_Device_Interface_List_SizeW(out size, ref guid, IntPtr.Zero, 0);
            if (rc != 0) throw new Exception("CM list size: 0x" + rc.ToString("X"));
            if (size <= 1) return new string[0];
            char[] buf = new char[size];
            rc = CM_Get_Device_Interface_ListW(ref guid, IntPtr.Zero, buf, size, 0);
            if (rc == 0x1A) continue; // CR_BUFFER_SMALL
            if (rc != 0) throw new Exception("CM list: 0x" + rc.ToString("X"));
            return new string(buf).Split(new char[] { '\0' }, StringSplitOptions.RemoveEmptyEntries);
        }
        throw new Exception("USB interface list kept changing");
    }

    public static string PortNumber(string path)
    {
        // KEY_QUERY_VALUE, RegDisposition_OpenExisting. This is an HKEY.
        IntPtr key;
        uint rc = CM_Open_Device_Interface_KeyW(path, 1, 1, out key, 0);
        if (rc != 0) return "CM key error 0x" + rc.ToString("X");
        try {
            uint type, value, bytes = 4;
            int error = RegQueryValueExW(key, "Port Number", IntPtr.Zero, out type, out value, ref bytes);
            if (error == 2) return "<missing>";
            if (error != 0) return "registry error " + error;
            if (type != 4 || bytes != 4 || value == 0) return "<invalid DWORD>";
            return value + " (USB" + value.ToString("D3") + ")";
        } finally { RegCloseKey(key); }
    }

    [StructLayout(LayoutKind.Sequential)]
    struct PortInfo2 {
        public IntPtr name, monitor, description;
        public uint flags, reserved;
    }
    [DllImport("winspool.drv", ExactSpelling=true, SetLastError=true)]
    static extern bool EnumPortsW(IntPtr server, uint level, IntPtr buf, uint size, out uint needed, out uint count);

    public static string[] Ports()
    {
        uint size, count, needed;
        if (!EnumPortsW(IntPtr.Zero, 2, IntPtr.Zero, 0, out size, out count)) {
            int error = Marshal.GetLastWin32Error();
            if (error != 122) throw new Win32Exception(error);
        }
        if (size == 0) return new string[0];
        if (size > 16 * 1024 * 1024) throw new Exception("Invalid port list size");
        IntPtr buf = Marshal.AllocHGlobal((int)size);
        try {
            if (!EnumPortsW(IntPtr.Zero, 2, buf, size, out needed, out count))
                throw new Win32Exception(Marshal.GetLastWin32Error());
            int stride = Marshal.SizeOf(typeof(PortInfo2));
            if (count > size / stride) throw new Exception("Invalid port count");
            List<string> lines = new List<string>();
            for (int i = 0; i < count; i++) {
                IntPtr ptr = new IntPtr(buf.ToInt64() + i * stride);
                PortInfo2 p = (PortInfo2)Marshal.PtrToStructure(ptr, typeof(PortInfo2));
                string name = Marshal.PtrToStringUni(p.name);
                if (name != null && name.StartsWith("USB", StringComparison.OrdinalIgnoreCase))
                    lines.Add(name + " | Monitor=" + Marshal.PtrToStringUni(p.monitor));
            }
            return lines.ToArray();
        } finally { Marshal.FreeHGlobal(buf); }
    }
}
'@

if (-not ('CpsUsbMonitor' -as [type])) { Add-Type -TypeDefinition $code }

'=== Present USBPRINT interfaces ==='
try {
    $paths = [CpsUsbMonitor]::Present()
    if ($paths.Length -eq 0) { '<none>' }
    foreach ($path in $paths) {
        $path
        '  Port Number = ' + [CpsUsbMonitor]::PortNumber($path)
        $parts = $path.Split('#')
        if ($parts.Length -eq 4 -and $parts[0] -eq '\\?\USB') {
            '  Instance ID = USB\' + $parts[1] + '\' + $parts[2]
        }
    }
} catch { 'Interface query failed: ' + $_.Exception.Message }

function Show-UsbCache([string]$subkey, [bool]$printers) {
    $root = $null
    try {
        $root = [Microsoft.Win32.Registry]::LocalMachine.OpenSubKey($subkey, $false)
        if ($null -eq $root) { 'Missing HKLM\' + $subkey; return }
        $found = $false
        foreach ($name in $root.GetSubKeyNames()) {
            if (!$printers -and $name -notmatch '^USB[0-9]+$') { continue }
            $key = $null
            try {
                $key = $root.OpenSubKey($name, $false)
                if ($null -eq $key) { continue }
                if ($printers) {
                    $port = [string]$key.GetValue('Port')
                    if ($port -notmatch '(^|,)\s*USB[0-9]+(,|$)') { continue }
                    $port + ' | Driver=' + $key.GetValue('Printer Driver') + ' | Queue=' + $name
                } else {
                    $name
                    foreach ($field in @('Device Path', 'Device Id')) {
                        '  ' + $field + ' = ' + $key.GetValue($field, '<missing>')
                    }
                    '  Value names = ' + ($key.GetValueNames() -join ', ')
                }
                $found = $true
            } catch { $name + ' | ' + $_.Exception.Message }
            finally { if ($null -ne $key) { $key.Close() } }
        }
        if (!$found) { '<none readable>' }
    } catch { $subkey + ' | ' + $_.Exception.Message }
    finally { if ($null -ne $root) { $root.Close() } }
}

'=== USB Monitor cache (may contain disconnected devices) ==='
Show-UsbCache 'SYSTEM\CurrentControlSet\Control\Print\Monitors\USB Monitor\Ports' $false
'=== Installed USB printer settings (cached) ==='
Show-UsbCache 'SYSTEM\CurrentControlSet\Control\Print\Printers' $true
if ($IncludePorts) {
    '=== Active port monitors (EnumPortsW) ==='
    try {
        $ports = [CpsUsbMonitor]::Ports()
        if ($ports.Length -eq 0) { '<none>' }
        $ports
    } catch { 'Port query failed: ' + $_.Exception.Message }
}
