// Core of the Windows installer: no WinForms here, so it is compiled both into
// the .NET Framework 4.8 app and into the cross-platform test project.
// Mirrors macos/Sources/Core.swift; both read shared/ux.json and are checked
// against shared/cases.json.
using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Globalization;
using System.IO;
using System.Linq;
using System.Security.Cryptography;
using System.Text;
using System.Text.RegularExpressions;

namespace Megamind.Installer
{
    public static class Contract
    {
        public const string SetupSchema = "megamind.setup/1";
        public const string Platform = "windows-x86_64";
        public static readonly string[] Modes = { "completo", "terminal", "agente" };
        public static readonly Dictionary<string, int> ExitForOutcome = new Dictionary<string, int>
        {
            { "ready", 0 }, { "personal", 0 }, { "installed", 0 }, { "pending", 4 }, { "action_required", 3 }, { "error", 1 }, { "unsupported", 2 },
        };

        public static string Sha256Hex(byte[] data)
        {
            using (var h = SHA256.Create())
                return string.Concat(h.ComputeHash(data).Select(b => b.ToString("x2", CultureInfo.InvariantCulture)));
        }
    }

    public class InstallerException : Exception
    {
        public InstallerException(string m) : base(m) { }
    }

    // Minimal JSON reader: objects → Dictionary, arrays → List, numbers → double.
    public static class Json
    {
        public static object Parse(string s)
        {
            int i = 0;
            var v = Value(s, ref i);
            Ws(s, ref i);
            if (i != s.Length) throw new FormatException("trailing data");
            return v;
        }

        static void Ws(string s, ref int i) { while (i < s.Length && char.IsWhiteSpace(s[i])) i++; }

        static object Value(string s, ref int i)
        {
            Ws(s, ref i);
            if (i >= s.Length) throw new FormatException("eof");
            char c = s[i];
            if (c == '{')
            {
                var d = new Dictionary<string, object>();
                i++; Ws(s, ref i);
                if (i < s.Length && s[i] == '}') { i++; return d; }
                while (true)
                {
                    Ws(s, ref i);
                    if (i >= s.Length || s[i] != '"') throw new FormatException("key");
                    var k = Str(s, ref i);
                    Ws(s, ref i);
                    if (i >= s.Length || s[i++] != ':') throw new FormatException(":");
                    d[k] = Value(s, ref i);
                    Ws(s, ref i);
                    if (i < s.Length && s[i] == ',') { i++; continue; }
                    if (i < s.Length && s[i] == '}') { i++; return d; }
                    throw new FormatException("object");
                }
            }
            if (c == '[')
            {
                var l = new List<object>();
                i++; Ws(s, ref i);
                if (i < s.Length && s[i] == ']') { i++; return l; }
                while (true)
                {
                    l.Add(Value(s, ref i));
                    Ws(s, ref i);
                    if (i < s.Length && s[i] == ',') { i++; continue; }
                    if (i < s.Length && s[i] == ']') { i++; return l; }
                    throw new FormatException("array");
                }
            }
            if (c == '"') return Str(s, ref i);
            if (Lit(s, ref i, "true")) return true;
            if (Lit(s, ref i, "false")) return false;
            if (Lit(s, ref i, "null")) return null;
            int start = i;
            while (i < s.Length && "+-0123456789.eE".IndexOf(s[i]) >= 0) i++;
            if (start == i) throw new FormatException("value");
            return double.Parse(s.Substring(start, i - start), CultureInfo.InvariantCulture);
        }

        static bool Lit(string s, ref int i, string lit)
        {
            if (string.CompareOrdinal(s, i, lit, 0, lit.Length) != 0) return false;
            i += lit.Length;
            return true;
        }

        static string Str(string s, ref int i)
        {
            var b = new StringBuilder();
            i++;
            while (i < s.Length)
            {
                char c = s[i++];
                if (c == '"') return b.ToString();
                if (c != '\\') { b.Append(c); continue; }
                if (i >= s.Length) break;
                char e = s[i++];
                switch (e)
                {
                    case 'n': b.Append('\n'); break;
                    case 't': b.Append('\t'); break;
                    case 'r': b.Append('\r'); break;
                    case 'b': b.Append('\b'); break;
                    case 'f': b.Append('\f'); break;
                    case 'u':
                        if (i + 4 > s.Length) throw new FormatException("escape");
                        b.Append((char)int.Parse(s.Substring(i, 4), NumberStyles.HexNumber, CultureInfo.InvariantCulture));
                        i += 4;
                        break;
                    default: b.Append(e); break;
                }
            }
            throw new FormatException("string");
        }

        public static Dictionary<string, object> Obj(object o, string k)
        {
            var d = o as Dictionary<string, object>;
            object v;
            return d != null && d.TryGetValue(k, out v) ? v as Dictionary<string, object> : null;
        }

        public static string Text(object o, string k)
        {
            var d = o as Dictionary<string, object>;
            object v;
            return d != null && d.TryGetValue(k, out v) ? v as string : null;
        }

        public static List<string> Strings(object o, string k)
        {
            var d = o as Dictionary<string, object>;
            object v;
            if (d == null || !d.TryGetValue(k, out v) || !(v is List<object>)) return null;
            var l = (List<object>)v;
            return l.All(x => x is string) ? l.Cast<string>().ToList() : null;
        }

        public static bool? Bool(object o, string k)
        {
            var d = o as Dictionary<string, object>;
            object v;
            return d != null && d.TryGetValue(k, out v) && v is bool ? (bool?)(bool)v : null;
        }
    }

    public class UXScreen
    {
        public string Title = "", Body = "", Outcome = "";
        public List<string> Actions = new List<string>();
        public bool AutoRecheck;
    }

    public class Screen
    {
        public string Key, Title, Body, Message = "";
        public List<string> Actions = new List<string>();
        public List<string> Consent = new List<string>();
        public bool AutoRecheck;
    }

    public class UX
    {
        public Dictionary<string, UXScreen> Screens = new Dictionary<string, UXScreen>();
        public Dictionary<string, string> Consent = new Dictionary<string, string>();
        public Dictionary<string, string> Labels = new Dictionary<string, string>();
        public Dictionary<string, string> Modes = new Dictionary<string, string>();

        public UX(string json)
        {
            var root = Json.Parse(json) as Dictionary<string, object>;
            if (root == null || Json.Text(root, "schema") != "megamind.installer.ux/1") throw new InstallerException("ux.json");
            foreach (var kv in Json.Obj(root, "screens"))
            {
                var s = kv.Value as Dictionary<string, object>;
                Screens[kv.Key] = new UXScreen
                {
                    Title = Json.Text(s, "title") ?? "", Body = Json.Text(s, "body") ?? "", Outcome = Json.Text(s, "outcome") ?? "",
                    Actions = Json.Strings(s, "actions") ?? new List<string>(), AutoRecheck = Json.Bool(s, "auto_recheck") ?? false,
                };
            }
            Consent = Map(root, "consent");
            Labels = Map(root, "labels");
            Modes = Map(root, "modes");
        }

        static Dictionary<string, string> Map(object root, string key)
        {
            var o = Json.Obj(root, key) ?? new Dictionary<string, object>();
            return o.Where(kv => kv.Value is string).ToDictionary(kv => kv.Key, kv => (string)kv.Value);
        }

        public Screen Get(string key)
        {
            UXScreen s;
            if (!Screens.TryGetValue(key, out s)) s = new UXScreen { Title = key, Actions = new List<string> { "close" } };
            return new Screen { Key = key, Title = s.Title, Body = s.Body, Actions = new List<string>(s.Actions), AutoRecheck = s.AutoRecheck };
        }
    }

    public static class Logic
    {
        /// Success is only shown when the result is well formed, belongs to this
        /// mode and platform and its outcome agrees with the exit code.
        public static Screen Present(Dictionary<string, object> r, int exit, string mode, string platform, UX ux)
        {
            var outcome = Json.Text(r, "outcome");
            int want;
            if (r == null || Json.Text(r, "schema") != Contract.SetupSchema || Json.Text(r, "mode") != mode || Json.Text(r, "platform") != platform
                || outcome == null || !Contract.ExitForOutcome.TryGetValue(outcome, out want) || want != exit
                || (outcome == "installed" && mode != "agente"))
                return ux.Get("app:no_result");
            var code = Json.Text(r, "code") ?? "";
            UXScreen byCode;
            var key = ux.Screens.TryGetValue(code, out byCode) && byCode.Outcome == outcome ? code : "outcome:" + outcome;
            var tokens = new List<string>();
            if (ux.Screens.ContainsKey(key) && ux.Screens[key].Actions.Contains("consent"))
            {
                tokens = Json.Strings(r, "consent") ?? new List<string>();
                if (tokens.Count == 0 || tokens.Any(t => !ux.Consent.ContainsKey(t)) || tokens.Distinct().Count() != tokens.Count)
                {
                    key = "outcome:" + outcome;
                    tokens = new List<string>();
                }
            }
            var s = ux.Get(key);
            if (outcome == "error" && Json.Bool(r, "retryable") != true) s.Actions.Remove("retry");
            if (mode != "completo") s.Actions.Remove("open_app");
            if (tokens.Count > 0)
            {
                var desktop = Json.Obj(Json.Obj(r, "components"), "desktop");
                var legacy = Json.Obj(r, "legacy");
                var values = new Dictionary<string, string>
                {
                    { "{legacy_identity}", Json.Text(legacy, "identity") ?? "anterior" },
                    { "{legacy_version}", Json.Text(legacy, "version") ?? "" },
                    { "{desktop_version}", Json.Text(desktop, "version") ?? "atual" },
                    { "{desktop_expected}", Json.Text(desktop, "expected") ?? "a nova versão" },
                };
                var text = string.Join("\n\n", tokens.Select(t =>
                {
                    var line = ux.Consent[t];
                    foreach (var kv in values) line = line.Replace(kv.Key, kv.Value);
                    return line.Replace(" )", ")");
                }));
                s.Body = s.Body.Replace("{consent_text}", text);
                s.Consent = tokens;
            }
            s.Message = Redact(Json.Text(r, "message") ?? "", "");
            return s;
        }

        public static Dictionary<string, object> ReadResult(string file, string lastResultLine)
        {
            string text = null;
            try
            {
                if (File.Exists(file) && new FileInfo(file).Length < (1 << 20)) text = File.ReadAllText(file, new UTF8Encoding(false));
            }
            catch (IOException) { }
            const string prefix = "MEGAMIND_SETUP_RESULT ";
            if (text == null && lastResultLine != null && lastResultLine.StartsWith(prefix, StringComparison.Ordinal)) text = lastResultLine.Substring(prefix.Length);
            if (text == null) return null;
            try { return Json.Parse(text.TrimStart('\uFEFF')) as Dictionary<string, object>; }
            catch (FormatException) { return null; }
        }

        static readonly Regex UrlPattern = new Regex(@"(https?://[^/\s'""<>?#]+)[/?#][^\s'""<>]*");
        static readonly Regex EmailPattern = new Regex(@"[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}");
        static readonly Regex SecretPattern = new Regex(@"\b(code|token|otp|secret|password|senha|verifier|challenge|codigo|código)(\s*[=:]\s*)[^\s,;&]+", RegexOptions.IgnoreCase);
        static readonly Regex OpaquePattern = new Regex(@"[A-Za-z0-9_-]{24,}");
        static readonly Regex HexOnly = new Regex(@"^[0-9a-fA-F]+$");

        /// Same rules as Core.swift: URL paths/queries, e-mails, codes, tokens
        /// and the profile directory never reach a log, report or the screen.
        public static string Redact(string line, string home)
        {
            if (line.StartsWith("MEGAMIND_SETUP_RESULT ", StringComparison.Ordinal)) return "MEGAMIND_SETUP_RESULT [omitido]";
            var s = line;
            if (!string.IsNullOrEmpty(home)) s = s.Replace(home, "~");
            s = UrlPattern.Replace(s, "$1/…");
            s = EmailPattern.Replace(s, "[e-mail]");
            s = SecretPattern.Replace(s, "$1$2[removido]");
            return OpaquePattern.Replace(s, m => HexOnly.IsMatch(m.Value) ? m.Value : "[removido]");
        }

        /// The sign-in link from mm login is accepted only for the configured site.
        public static Uri LoginUrl(string line, string site)
        {
            var t = line.Trim();
            Uri u, s;
            if (!t.StartsWith("https://", StringComparison.Ordinal) || t.Contains(" ")
                || !Uri.TryCreate(t, UriKind.Absolute, out u) || !Uri.TryCreate(site, UriKind.Absolute, out s)) return null;
            if (u.Scheme != "https" || !string.Equals(u.Host, s.Host, StringComparison.OrdinalIgnoreCase) || u.Port != s.Port || u.UserInfo != "") return null;
            return u;
        }
    }

    public class EmbeddedManifest
    {
        public string Channel, Site, Version;
        public Dictionary<string, KeyValuePair<string, string>> Assistants = new Dictionary<string, KeyValuePair<string, string>>();
    }

    public static class Package
    {
        /// read(name) returns an embedded resource ("manifest.json",
        /// "assistants/<mode>.ps1") or null. The manifest must match the hash
        /// compiled into the binary; each assistant must match the manifest.
        public static EmbeddedManifest Load(Func<string, byte[]> read, string manifestSha256, string channel)
        {
            var data = read("manifest.json");
            if (data == null || Contract.Sha256Hex(data) != manifestSha256) throw new InstallerException("manifest");
            Dictionary<string, object> root;
            try { root = Json.Parse(new UTF8Encoding(false, true).GetString(data)) as Dictionary<string, object>; }
            catch (Exception) { throw new InstallerException("manifest"); }
            var site = Json.Text(root, "site");
            if (root == null || Json.Text(root, "schema") != "megamind.installer.v1" || Json.Text(root, "platform") != "windows-x64"
                || Json.Text(root, "channel") != channel || site == null || !site.StartsWith("https://", StringComparison.Ordinal))
                throw new InstallerException("manifest");
            var m = new EmbeddedManifest { Channel = channel, Site = site, Version = Json.Text(root, "version") ?? "" };
            var list = Json.Obj(root, "assistants");
            foreach (var mode in Contract.Modes)
            {
                var a = Json.Obj(list, mode);
                if (Json.Text(a, "file") != mode + ".ps1" || Json.Text(a, "sha256") == null) throw new InstallerException("manifest");
                m.Assistants[mode] = new KeyValuePair<string, string>(mode + ".ps1", Json.Text(a, "sha256"));
            }
            foreach (var mode in Contract.Modes) Assistant(m, mode, read);
            return m;
        }

        public static byte[] Assistant(EmbeddedManifest m, string mode, Func<string, byte[]> read)
        {
            KeyValuePair<string, string> a;
            if (!m.Assistants.TryGetValue(mode, out a)) throw new InstallerException(mode);
            var data = read("assistants/" + a.Key);
            if (data == null || Contract.Sha256Hex(data) != a.Value) throw new InstallerException(mode);
            return data;
        }
    }

    public static class Launch
    {
        /// PowerShell command that re-checks the file hash and runs the exact
        /// verified text as a script block: no -ExecutionPolicy change, no
        /// script file execution, AMSI and constrained language still apply.
        public static string Loader(string scriptPath, string sha256)
        {
            return "$ErrorActionPreference = 'Stop'\n"
                + "$b = [IO.File]::ReadAllBytes('" + scriptPath.Replace("'", "''") + "')\n"
                + "$h = -join ([Security.Cryptography.SHA256]::Create().ComputeHash($b) | ForEach-Object { $_.ToString('x2') })\n"
                + "if ($h -ne '" + sha256 + "') { [Console]::Error.WriteLine('Megamind: assistente alterado; nada foi executado.'); exit 97 }\n"
                + "$t = [Text.Encoding]::UTF8.GetString($b).TrimStart([char]0xFEFF)\n"
                + "& ([ScriptBlock]::Create($t))\n"
                + "exit 0\n";
        }

        public static string EncodedArguments(string loader)
        {
            return "-NoLogo -NoProfile -NonInteractive -EncodedCommand " + Convert.ToBase64String(Encoding.Unicode.GetBytes(loader));
        }

        static readonly string[] DroppedPrefixes = { "MEGAMIND_", "HERDR_", "AGENT_VERSION", "PSMODULEPATH", "POWERSHELL_" };

        /// Inherited environment minus anything that could redirect downloads
        /// or change the assistant's behaviour; private TEMP.
        public static Dictionary<string, string> BaseEnvironment(IDictionary<string, string> inherited, string tmp)
        {
            var env = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
            foreach (var kv in inherited)
                if (!DroppedPrefixes.Any(p => kv.Key.StartsWith(p, StringComparison.OrdinalIgnoreCase))) env[kv.Key] = kv.Value;
            env["TEMP"] = tmp;
            env["TMP"] = tmp;
            return env;
        }

        public static Dictionary<string, string> AssistantEnvironment(Dictionary<string, string> b, string result, bool check, IList<string> consent)
        {
            var env = new Dictionary<string, string>(b, StringComparer.OrdinalIgnoreCase);
            env["MEGAMIND_SETUP_UI"] = "native";
            env["MEGAMIND_SETUP_RESULT"] = result;
            if (check) env["MEGAMIND_SETUP_CHECK"] = "1";
            if (consent.Count > 0) env["MEGAMIND_SETUP_CONSENT"] = string.Join(",", consent);
            return env;
        }

        public static string MakeWorkDir()
        {
            var dir = Path.Combine(Path.GetTempPath(), "megamind-instalador-" + Guid.NewGuid().ToString("N"));
            Directory.CreateDirectory(dir);
            return dir;
        }
    }

    /// Child process with stdin closed and no console window; merged output by line.
    public class Child
    {
        readonly Process process = new Process();
        int pending = 3; // stdout EOF, stderr EOF, process exit
        int reported;
        int exitCode;
        Action<int> onExit;

        public Child(string exe, string arguments, Dictionary<string, string> env, string dir)
        {
            var si = process.StartInfo;
            si.FileName = exe;
            si.Arguments = arguments;
            si.WorkingDirectory = dir;
            si.UseShellExecute = false;
            si.CreateNoWindow = true;
            si.RedirectStandardInput = true;
            si.RedirectStandardOutput = true;
            si.RedirectStandardError = true;
            si.StandardOutputEncoding = new UTF8Encoding(false);
            si.StandardErrorEncoding = new UTF8Encoding(false);
            si.EnvironmentVariables.Clear();
            foreach (var kv in env) si.EnvironmentVariables[kv.Key] = kv.Value;
            process.EnableRaisingEvents = true;
        }

        public int Id { get { return process.Id; } }

        public void Start(Action<string> onLine, Action<int> exited)
        {
            onExit = exited;
            object gate = new object();
            DataReceivedEventHandler h = (s, e) =>
            {
                if (e.Data == null) { Done(); return; }
                lock (gate) onLine(e.Data);
            };
            process.OutputDataReceived += h;
            process.ErrorDataReceived += h;
            // A leftover grandchild may keep the pipes open: never wait more
            // than 3 s after exit for the end of output.
            process.Exited += (s, e) =>
            {
                Done();
                System.Threading.ThreadPool.QueueUserWorkItem(_ =>
                {
                    System.Threading.Thread.Sleep(3000);
                    while (System.Threading.Interlocked.CompareExchange(ref pending, 0, 0) > 0) Done();
                });
            };
            process.Start();
            process.StandardInput.Close();
            process.BeginOutputReadLine();
            process.BeginErrorReadLine();
        }

        void Done()
        {
            if (System.Threading.Interlocked.Decrement(ref pending) != 0) return;
            if (System.Threading.Interlocked.Exchange(ref reported, 1) != 0) return;
            exitCode = process.ExitCode;
            onExit(exitCode);
        }

        public bool Running { get { try { return !process.HasExited; } catch (InvalidOperationException) { return false; } } }

        public void Kill()
        {
            if (!Running) return;
            // Stop the whole tree (assistant and the downloads it started).
            var taskkill = Path.Combine(Environment.SystemDirectory, "taskkill.exe");
            if (File.Exists(taskkill))
            {
                using (var p = Process.Start(new ProcessStartInfo(taskkill, "/T /F /PID " + process.Id) { CreateNoWindow = true, UseShellExecute = false })) p.WaitForExit(10000);
            }
            else process.Kill();
        }
    }

    /// Redacted log rotated once per launch. Never receives mm login output.
    public class Log
    {
        readonly string path, home;
        readonly List<string> lines = new List<string>();
        readonly object gate = new object();

        public Log(string dir, string home)
        {
            this.home = home;
            Directory.CreateDirectory(dir);
            path = Path.Combine(dir, "Instalador.log");
            var old = Path.Combine(dir, "Instalador.1.log");
            try { if (File.Exists(old)) File.Delete(old); if (File.Exists(path)) File.Move(path, old); } catch (IOException) { }
            File.WriteAllText(path, "");
        }

        public string Write(string raw)
        {
            var line = Logic.Redact(raw, home);
            lock (gate)
            {
                lines.Add(line);
                try { File.AppendAllText(path, line + Environment.NewLine, new UTF8Encoding(false)); } catch (IOException) { }
            }
            return line;
        }

        public string Text { get { lock (gate) return string.Join(Environment.NewLine, lines); } }
    }
}
