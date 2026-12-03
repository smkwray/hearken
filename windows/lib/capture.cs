using System;
using System.IO;
using System.Net;
using System.Net.Sockets;
using System.Threading;
using System.Diagnostics;
using NAudio.Wave;
using NAudio.MediaFoundation;

namespace AudioBridge {
  // Passive WASAPI loopback of the DEFAULT render device, resampled in-process to
  // 48 kHz / 16-bit / stereo and streamed to the Mac over TCP (auto-reconnecting).
  //
  // This is a READ-ONLY copy of the audio stream. It does NOT reroute audio, change
  // the default device, or add latency to local playback. Anything that ever went
  // wrong here could only affect the copy sent to the Mac -- never what you hear.
  //
  // Usage: capture.exe <host> <port> [--bind <local IPv4> | --relay <send buffer bytes>]
  class Capture {
    static void Main(string[] args) {
      if (args.Length == 2 && args[0] == "--self-test" && args[1] == "network-capture") {
        Console.WriteLine("network-capture-v1");
        return;
      }
      bool relay = args.Length == 4 && args[2] == "--relay";
      IPAddress source = args.Length == 4 && args[2] == "--bind" ? IPAddress.Parse(args[3]) : null;
      if (args.Length > 2 && !relay && source == null) throw new ArgumentException("invalid capture network options");
      string host = args.Length > 0 ? args[0] : "127.0.0.1";
      int port = args.Length > 1 ? int.Parse(args[1]) : 45001;
      MediaFoundationApi.Startup();
      var outFmt = new WaveFormat(48000, 16, 2);
      Console.Error.WriteLine("target " + host + ":" + port + " -> 48000/16/2");
      while (true) {
        try {
          using (var client = new TcpClient()) {
            if (source != null) {
              client.Client.Bind(new IPEndPoint(source, 0));
              client.Connect(IPAddress.Parse(host), port);
            } else {
              client.Connect(host, port);
            }
            if (relay) {
              if (host != "127.0.0.1") throw new ArgumentException("relay address must be loopback");
              client.SendBufferSize = int.Parse(args[3]);
              client.ReceiveTimeout = 5000;
            }
            client.NoDelay = true;
            // Bound writes to a dead / half-open peer (Windows sleep/wake) so this
            // loop reconnects instead of blocking. Disposing the stale TcpClient on
            // failure also sends a FIN to the Mac, which lets its ffmpeg listener stop
            // reading the dead socket and accept our fresh connection. Keepalive is the
            // backstop for the silent path, where writes are too sparse to fill the
            // send buffer and trip SendTimeout on their own.
            client.SendTimeout = 5000;
            EnableKeepAlive(client.Client, 10000, 1000);
            Console.Error.WriteLine("connected");
            RunCapture(client.GetStream(), outFmt, relay);
          }
        } catch (Exception e) {
          Console.Error.WriteLine("link down (" + e.Message + "); retrying...");
        }
        Thread.Sleep(1000);
      }
    }

    // EnableKeepAlive turns on TCP keepalive with a short idle/interval (ms) so the
    // OS tears down a half-open connection in seconds, not the 2-hour Windows default.
    static void EnableKeepAlive(Socket sock, uint idleMs, uint intervalMs) {
      try {
        byte[] cfg = new byte[12];
        BitConverter.GetBytes((uint)1).CopyTo(cfg, 0);    // keepalive on
        BitConverter.GetBytes(idleMs).CopyTo(cfg, 4);     // idle before first probe
        BitConverter.GetBytes(intervalMs).CopyTo(cfg, 8); // gap between probes
        sock.IOControl(IOControlCode.KeepAliveValues, cfg, null);
      } catch {}
    }

    // IsSilent reports whether an s16le block is at/below the squelch threshold
    // (peak |sample|). thr<=0 disables (treat everything as "has sound").
    static bool IsSilent(byte[] b, int n, int thr) {
      if (thr <= 0) return false;
      for (int i = 0; i + 1 < n; i += 2) {
        short s = (short)(b[i] | (b[i + 1] << 8));
        int a = s < 0 ? -s : s;
        if (a > thr) return false;
      }
      return true;
    }

    // The transform accepts partial input blocks. Cap its read-ahead on formats
    // that actually need resampling or channel conversion.
    sealed class ShortReads : IWaveProvider {
      readonly IWaveProvider source;
      readonly int block;
      public ShortReads(IWaveProvider source) {
        this.source = source;
        block = source.WaveFormat.ConvertLatencyToByteSize(20);
      }
      public WaveFormat WaveFormat { get { return source.WaveFormat; } }
      public int Read(byte[] buffer, int offset, int count) {
        return source.Read(buffer, offset, Math.Min(count, block));
      }
    }

    static void RunCapture(Stream outStream, WaveFormat outFmt, bool relay) {
      var cap = new WasapiLoopbackCapture();
      var srcFmt = cap.WaveFormat;
      Console.Error.WriteLine("capturing " + srcFmt.SampleRate + "Hz/" + srcFmt.Channels + "ch " + srcFmt.Encoding);
      var buf = new BufferedWaveProvider(srcFmt) {
        BufferDuration = TimeSpan.FromSeconds(5),
        DiscardOnBufferOverflow = true,
        ReadFully = true
      };
      cap.DataAvailable += (s, a) => { try { buf.AddSamples(a.Buffer, 0, a.BytesRecorded); } catch {} };
      var stop = new ManualResetEventSlim(false);
      cap.RecordingStopped += (s, a) => stop.Set();
      // The usual stereo mix needs only a sample conversion. Asking the MF
      // transform to read a live, zero-filling source a second at a time adds
      // a second of silence and backlog even when no rate conversion is needed.
      bool nativeStereo = srcFmt.SampleRate == outFmt.SampleRate && srcFmt.Channels == 2;
      bool floatMix = srcFmt.Encoding == WaveFormatEncoding.IeeeFloat && srcFmt.BitsPerSample == 32;
      bool pcmMix = srcFmt.Encoding == WaveFormatEncoding.Pcm && srcFmt.BitsPerSample == 16;
      using (var resampler = nativeStereo && (floatMix || pcmMix) ? null :
          new MediaFoundationResampler(new ShortReads(buf), outFmt) { ResamplerQuality = 60 }) {
        IWaveProvider pcm = resampler;
        if (resampler == null) {
          pcm = floatMix ? (IWaveProvider)new WaveFloatTo16Provider(buf) : buf;
        }
        cap.StartRecording();
        int bps = outFmt.AverageBytesPerSecond;
        int interval = 20;
        int chunk = bps * interval / 1000; chunk -= chunk % (outFmt.Channels * 2);
        byte[] tmp = new byte[chunk];
        byte[] relayBlock = relay ? new byte[chunk + 2] : null;
        // Silence suppression (squelch): don't ship a constant 1.5 Mbps of digital
        // silence. Stop transmitting once the audio has been silent for `hold`;
        // resume instantly on the first real sample. While suppressed, trickle one
        // chunk every `keepaliveMs` to keep the TCP/NAT path warm and the receiver
        // primed (~a few kbps vs 1.5 Mbps). BRIDGE_SQUELCH=0 disables (old behavior).
        int squelch = 16, sqEnv; // peak |s16| threshold (~-66 dBFS); env override below
        if (int.TryParse(Environment.GetEnvironmentVariable("BRIDGE_SQUELCH"), out sqEnv)) squelch = sqEnv;
        const long holdMs = 250;      // keep sending this long after the last sound (tail)
        const long keepaliveMs = 2000; // max gap between transmitted chunks while silent
        Console.Error.WriteLine("squelch threshold=" + squelch + " (0=off), hold=" + holdMs + "ms");
        var sw = Stopwatch.StartNew();
        long written = 0;
        long lastSoundMs = 0, lastSentMs = 0;
        try {
          while (!stop.IsSet) {
            long target = (long)(sw.Elapsed.TotalSeconds * bps);
            while (written < target) {
              int n = pcm.Read(tmp, 0, tmp.Length);
              if (n <= 0) break;
              written += n; // advance the clock regardless of whether we transmit
              long nowMs = sw.ElapsedMilliseconds;
              bool silent = IsSilent(tmp, n, squelch);
              if (!silent) lastSoundMs = nowMs;
              bool inHold = (nowMs - lastSoundMs) < holdMs;
              bool keepalive = (nowMs - lastSentMs) >= keepaliveMs;
              if (!silent || inHold || keepalive) {
                if (relay) {
                  relayBlock[0] = (byte)(n >> 8);
                  relayBlock[1] = (byte)n;
                  Buffer.BlockCopy(tmp, 0, relayBlock, 2, n);
                  outStream.Write(relayBlock, 0, n + 2);
                  if (outStream.Read(relayBlock, 0, 1) != 1 || relayBlock[0] != 1)
                    throw new IOException("relay closed before writing audio");
                } else {
                  outStream.Write(tmp, 0, n);
                }
                lastSentMs = nowMs;
              }
            }
            outStream.Flush();
            Thread.Sleep(interval);
          }
        } finally {
          try { cap.StopRecording(); } catch {}
          try { cap.Dispose(); } catch {}
        }
      }
    }
  }
}
