<div align="center">
  <img src="assets/icon-windows-1024.png" width="120" alt="hearken"/>
  <h1>hearken</h1>
  <p>Low-latency system-audio bridge between a Mac and a Windows PC.</p>
</div>

hearken plays the system audio of one computer on another in real time, in either direction or both at once. It works between a Mac host and a Windows client; Mac-to-Mac and Windows-to-Windows are not implemented. It runs as a menubar or tray app built with Go and [Wails](https://wails.io).

## Install

The install scripts build from this checkout and need Go 1.23 or later, Node, and Wails v2.12.0 (`go install github.com/wailsapp/wails/v2/cmd/wails@v2.12.0`).

On the Mac (host), with Homebrew and the Xcode command-line tools installed:

```bash
bash install/install-mac.sh
```

This installs ffmpeg and BlackHole 2ch, builds `hearken.app` and its audio helpers, signs the app with a self-signed certificate so the microphone permission survives rebuilds, copies it to `/Applications`, and loads a login agent. Then click the menubar icon, choose **Open hearken**, and allow the microphone prompt once.

On Windows (client), which needs .NET Framework 4.x (included with Windows 10 and 11):

```powershell
powershell -ExecutionPolicy Bypass -File install\install-windows.ps1
```

This builds `hearken.exe` and its audio helpers, registers a logon task, and adds Start menu and Installed apps entries. Running it with `-Uninstall` removes the task and entries.

Without Go, Node and Wails, you can use a prebuilt app from the [Releases](https://github.com/smkwray/hearken/releases) page: put `hearken.app` or `hearken.exe` in `build/bin/` before running the install script, which still sets up everything else. Use the same release on both computers. The macOS download is not notarized, so right-click it and choose **Open** the first time.

## Use

1. Click the menubar or tray icon and choose **Open hearken**. On macOS, opening hearken from Spotlight, Raycast or Launchpad brings up the same window.
2. Leave the role on **Auto**, which makes the Mac the host (it listens) and Windows the client (it connects).
3. On the client, press **Scan** to find hosts on the selected network, or type the address the host shows under **This device**, then press **Save**.
4. Choose the same direction on both machines: **Host→Client** (Mac audio on Windows), **Client→Host** (Windows audio on the Mac) or **Both**, and set the volume.
5. Close the window. hearken keeps running, and the client reconnects at every login while "Start bridge automatically on launch" is on (the default). **Quit hearken** in the icon menu stops the bridge.

When the Mac sends audio, hearken switches its output to a multi-output device named Bridge Out, which plays through your current output and feeds BlackHole for capture. Windows audio plays on the Mac's selected output with **Client→Host**, and on its built-in headphones or speakers with **Both**. Windows playback follows the default output device, including Bluetooth headphones that connect later.

With **Client→Host**, the Mac's slider is the **Link volume**: how loud the Windows audio plays on the Mac. It changes at once, without restarting the stream. The Windows window shows and sets the same value. While the bridge runs, the Windows machine keeps its own speakers muted, so its audio plays only on the Mac, and its volume keys step the link volume (mute toggles it) instead of the Windows volume. When the bridge stops, or when you turn that setting off, the Windows keys and mute go back to how they were, so headphones plugged into the Windows machine work as usual. While the Mac is not answering, the keys do nothing. Endpoint mute may not silence an app that plays in exclusive mode. The Mac's own keys still set its output volume. Both tray menus show the current link volume. To keep the Windows speakers and volume keys to themselves, turn off "While streaming, mute this PC and use its volume keys for the link". Link control uses TCP port 45002 on the Mac, on the same address as port 45001.

For **Client→Host** on a Mac, quit hearken, edit `playoutMs` in
`~/Library/Application Support/hearken/config.json`, and reopen hearken.
It defaults to 140 ms and accepts 50–240 ms. A higher value tolerates more jitter and adds delay.

## Networking

Port 45000 carries the host's audio and port 45001 carries the client's, as 48 kHz 16-bit stereo. Port 45002 carries link volume for **Client→Host**. In **Tailscale** mode the host listens only on its Tailscale IPv4 address. Enter that address on the client. In **Local network** mode the host listens on all IPv4 interfaces. Use its LAN address and allow the ports for your direction through the host's firewall.

To encrypt a local link, enable **Encrypt** on both devices, copy the host's pairing code and save it on the client. **New code** replaces the host's key, so copy the new code to the client before reconnecting. Use plain Local network when connecting to an older release on a trusted LAN.

## Security and limitations

- **Tailscale** uses your tailnet's authentication and encryption. **Local network** with **Encrypt** uses the pairing code to authenticate both devices and encrypt audio and link control. Plain **Local network** has no authentication or encryption. Anyone who can reach its ports can listen, send audio, or change the link volume. Keep those ports off the public internet.
- Pairing codes are long-lived keys with no forward secrecy. Anyone who records encrypted traffic and later obtains the pairing code can decrypt that traffic. Connection timing and traffic sizes remain visible.
- With Local network encryption, audio still travels unencrypted between hearken and its audio helpers through connections on each computer. Use hearken on computers you control and whose operating system and accounts you trust. Network encryption does not protect audio from other local accounts.

- After a network stall, Mac-to-Windows audio skips ahead: the Mac queues at most about half a second and drops older audio, and the Windows player trims a late burst back to its normal buffer. Windows-to-Mac audio is not trimmed, so a stall makes it play late.
- Bluetooth headphones add their own latency, which hearken cannot measure. Use a wired output if latency matters.

## Troubleshooting

- If hearken refuses to start on Windows because Administrators owns its settings folder, as can happen after running the installer as administrator, rename `%APPDATA%\hearken` to `hearken-backup`. Start hearken as your usual Windows user so it can recreate the folder, then choose your network mode again.
- Windows hears nothing although both sides show as connected: the Mac host probably lacks microphone permission and is sending silence. Grant it in System Settings → Privacy & Security → Microphone.
- Crackles or dropouts: press **Mark glitch** when you hear one. It marks the moment in the log (`~/Library/Application Support/hearken/hearken.log` on macOS, `%APPDATA%\hearken\hearken.log` on Windows) beside the sender and receiver measurements.

## Dependencies and licenses

The macOS dependencies are installed, not bundled. `NAudio.dll` is included in this repository and in the Windows release archive.

| Dependency | Used for | License |
|---|---|---|
| [BlackHole 2ch](https://existential.audio/blackhole/) | macOS system-audio capture | GPL-3.0 |
| [ffmpeg](https://ffmpeg.org) | macOS playback | LGPL/GPL |
| [NAudio](https://github.com/naudio/NAudio) | Windows capture and playback | MIT |
| [Wails](https://wails.io) | app shell | MIT |
| [Tailscale](https://tailscale.com) (optional) | network transport | BSD-3-Clause |

## License

MIT. See [LICENSE](LICENSE).
