// WinForms shell of "Instalar Megamind" (.NET Framework 4.8, ships with
// Windows 10/11). All decisions live in Core.cs; this file shows screens,
// runs the verified assistant and reacts to buttons.
using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Drawing;
using System.IO;
using System.Linq;
using System.Reflection;
using System.Runtime.InteropServices;
using System.Security.Principal;
using System.Text;
using System.Threading;
using System.Windows.Forms;

namespace Megamind.Installer
{
    static class Program
    {
        internal static byte[] Resource(string name)
        {
            using (var s = Assembly.GetExecutingAssembly().GetManifestResourceStream(name))
            {
                if (s == null) return null;
                var m = new MemoryStream();
                s.CopyTo(m);
                return m.ToArray();
            }
        }

        [STAThread]
        static int Main(string[] args)
        {
            // Headless self-check for verify-windows.ps1: no window, no assistant.
            if (args.Length == 1 && args[0] == "--verificar-pacote")
            {
                try { Package.Load(Resource, BuildInfo.ManifestSha256, BuildInfo.Channel); return 0; }
                catch (InstallerException) { return 1; }
            }
            Application.EnableVisualStyles();
            Application.SetCompatibleTextRenderingDefault(false);
            Application.Run(new MainForm());
            return 0;
        }
    }

    class MainForm : Form
    {
        readonly Label title = new Label { AutoSize = true, Font = new Font(SystemFonts.MessageBoxFont.FontFamily, 14f, FontStyle.Bold) };
        readonly Label body = new Label { AutoSize = true, MaximumSize = new Size(520, 0) };
        readonly ComboBox modePicker = new ComboBox { DropDownStyle = ComboBoxStyle.DropDownList, Width = 360 };
        readonly ProgressBar progress = new ProgressBar { Style = ProgressBarStyle.Marquee, Width = 520, Height = 14 };
        readonly Label step = new Label { AutoSize = true, MaximumSize = new Size(520, 0), ForeColor = SystemColors.GrayText };
        readonly FlowLayoutPanel buttons = new FlowLayoutPanel { AutoSize = true, FlowDirection = FlowDirection.LeftToRight };
        readonly LinkLabel detailsToggle = new LinkLabel { Text = "Mostrar detalhes", AutoSize = true };
        readonly TextBox details = new TextBox { Multiline = true, ReadOnly = true, ScrollBars = ScrollBars.Vertical, Width = 520, Height = 140, Visible = false, Font = new Font(FontFamily.GenericMonospace, 8.5f) };
        readonly System.Windows.Forms.Timer recheckTimer = new System.Windows.Forms.Timer { Interval = 15000 };

        static readonly string LocalAppData = Environment.GetFolderPath(Environment.SpecialFolder.LocalApplicationData);
        static readonly string Home = Environment.GetFolderPath(Environment.SpecialFolder.UserProfile);
        static readonly string MmExe = Path.Combine(LocalAppData, @"Programs\Megamind\mm.exe");
        static readonly string DesktopExe = Path.Combine(LocalAppData, @"Programs\herdr-app\herdr-app.exe");
        static readonly string StateDir = Path.Combine(LocalAppData, @"Megamind\Instalador");
        static readonly string PowerShell = Path.Combine(Environment.SystemDirectory, @"WindowsPowerShell\v1.0\powershell.exe");

        UX ux;
        Log log;
        EmbeddedManifest manifest;
        Mutex single;
        string mode = "completo";
        List<string> granted = new List<string>();
        Child child;
        bool cancelled;
        Uri loginLink;
        Screen screen;
        int rechecks;

        public MainForm()
        {
            Text = BuildInfo.Channel == "dev" ? "Instalar Megamind (dev)" : "Instalar Megamind";
            FormBorderStyle = FormBorderStyle.FixedDialog;
            MaximizeBox = false;
            StartPosition = FormStartPosition.CenterScreen;
            AutoSize = true;
            AutoSizeMode = AutoSizeMode.GrowAndShrink;
            Padding = new Padding(20);
            var layout = new FlowLayoutPanel { FlowDirection = FlowDirection.TopDown, AutoSize = true, WrapContents = false };
            if (BuildInfo.Channel == "dev") layout.Controls.Add(new Label { Text = "Canal de desenvolvimento – não distribuir", ForeColor = Color.Firebrick, AutoSize = true });
            layout.Controls.AddRange(new Control[] { title, body, modePicker, progress, step, buttons, detailsToggle, details });
            Controls.Add(layout);
            detailsToggle.LinkClicked += (s, e) => { details.Visible = !details.Visible; detailsToggle.Text = details.Visible ? "Ocultar detalhes" : "Mostrar detalhes"; };
            recheckTimer.Tick += (s, e) => { recheckTimer.Stop(); if (child == null && screen != null && screen.AutoRecheck) RunAssistant(true); };
            Shown += (s, e) => Begin();
        }

        void Begin()
        {
            var table = Program.Resource("ux.json");
            if (table == null) { Fatal(); return; }
            ux = new UX(new UTF8Encoding(false).GetString(table));
            log = new Log(Path.Combine(LocalAppData, @"Megamind\Logs"), Home);
            log.Write("Instalador Megamind " + BuildInfo.Version + " canal=" + BuildInfo.Channel);
            foreach (var m in Contract.Modes) modePicker.Items.Add(ux.Modes.ContainsKey(m) ? ux.Modes[m] : m);
            if (RuntimeInformation.OSArchitecture != Architecture.X64) { Show(ux.Get("app:unsupported")); return; }
            if (new WindowsPrincipal(WindowsIdentity.GetCurrent()).IsInRole(WindowsBuiltInRole.Administrator)) { Show(ux.Get("app:elevated")); return; }
            bool created;
            single = new Mutex(true, @"Local\MegamindInstalador", out created);
            if (!created) { Show(ux.Get("app:busy")); return; }
            try { manifest = Package.Load(Program.Resource, BuildInfo.ManifestSha256, BuildInfo.Channel); }
            catch (InstallerException) { log.Write("pacote: verificação falhou"); Show(ux.Get("app:package_invalid")); return; }
            try
            {
                var saved = File.ReadAllText(Path.Combine(StateDir, "modo")).Trim();
                if (Contract.Modes.Contains(saved)) mode = saved;
            }
            catch (Exception e) when (e is IOException || e is UnauthorizedAccessException) { }
            modePicker.SelectedIndex = Array.IndexOf(Contract.Modes, mode);
            RunAssistant(true);
        }

        void Fatal()
        {
            Show(new Screen { Key = "fatal", Title = "Instalador danificado", Body = "O instalador está incompleto. Baixe-o novamente pelo site do Megamind.", Actions = new List<string> { "close" } });
        }

        void Show(Screen s, bool busy = false)
        {
            screen = s;
            title.Text = s.Title;
            body.Text = s.Body;
            modePicker.Visible = s.Actions.Contains("install");
            progress.Visible = busy;
            if (!busy) step.Text = "";
            if (!string.IsNullOrEmpty(s.Message)) AppendDetail("Mensagem do assistente: " + s.Message);
            buttons.Controls.Clear();
            foreach (var action in s.Actions)
            {
                var b = new Button { Text = ux != null && ux.Labels.ContainsKey(action) ? ux.Labels[action] : action, AutoSize = true, Tag = action };
                if (action == "reopen_browser") b.Enabled = loginLink != null;
                b.Click += (o, e) => Act((string)((Button)o).Tag);
                buttons.Controls.Add(b);
                if (action == s.Actions[0]) AcceptButton = b;
            }
        }

        void AppendDetail(string line)
        {
            details.AppendText(line + Environment.NewLine);
        }

        void Act(string action)
        {
            var site = manifest != null ? manifest.Site : BuildInfo.Site;
            switch (action)
            {
                case "install":
                    mode = Contract.Modes[Math.Max(0, modePicker.SelectedIndex)];
                    granted = new List<string>();
                    try { Directory.CreateDirectory(StateDir); File.WriteAllText(Path.Combine(StateDir, "modo"), mode); }
                    catch (Exception e) when (e is IOException || e is UnauthorizedAccessException) { }
                    RunAssistant(false);
                    break;
                case "retry": RunAssistant(false); break;
                case "recheck": rechecks = 0; RunAssistant(true); break;
                case "consent":
                    // Explicit click only; tokens were requested by the verified
                    // assistant and filtered against the shared whitelist.
                    granted = granted.Union(screen.Consent).OrderBy(t => t, StringComparer.Ordinal).ToList();
                    log.Write("consentimento concedido: " + string.Join(",", granted));
                    RunAssistant(false);
                    break;
                case "login": RunLogin(site); break;
                case "reopen_browser": if (loginLink != null) OpenUrl(loginLink.AbsoluteUri); break;
                case "open_app": OpenDesktop(); break;
                case "open_invites": OpenUrl(site + "/app#convites"); break;
                case "open_download": OpenUrl(site + "/baixar"); break;
                case "open_git": OpenUrl("https://git-scm.com/downloads/win"); break;
                case "save_report": SaveReport(); break;
                case "cancel": ConfirmCancel(); break;
                default: Close(); break;
            }
        }

        static void OpenUrl(string url)
        {
            Process.Start(new ProcessStartInfo(url) { UseShellExecute = true });
        }

        static Dictionary<string, string> Inherited()
        {
            var d = new Dictionary<string, string>(StringComparer.OrdinalIgnoreCase);
            foreach (System.Collections.DictionaryEntry e in Environment.GetEnvironmentVariables()) d[(string)e.Key] = (string)e.Value;
            return d;
        }

        void RunAssistant(bool check)
        {
            if (manifest == null) return;
            recheckTimer.Stop();
            byte[] data;
            try { data = Package.Assistant(manifest, mode, Program.Resource); }
            catch (InstallerException) { log.Write("pacote: assistente " + mode + " não confere"); Show(ux.Get("app:package_invalid")); return; }
            string work, script, result;
            try
            {
                work = Launch.MakeWorkDir();
                script = Path.Combine(work, "assistente.ps1");
                File.WriteAllBytes(script, data);
                result = Path.Combine(work, "resultado.json");
            }
            catch (Exception e) when (e is IOException || e is UnauthorizedAccessException) { Show(ux.Get("app:no_result")); return; }
            var env = Launch.AssistantEnvironment(Launch.BaseEnvironment(Inherited(), work), result, check, check ? new List<string>() : granted);
            log.Write("assistente: modo=" + mode + " verificar=" + check + " consentimento=" + (check ? "" : string.Join(",", granted)));
            Show(ux.Get(check ? "app:checking" : "app:running"), true);
            cancelled = false;
            string last = null;
            var sha = manifest.Assistants[mode].Value;
            var c = new Child(PowerShell, Launch.EncodedArguments(Launch.Loader(script, sha)), env, work);
            child = c;
            try
            {
                c.Start(raw =>
                {
                    if (raw.StartsWith("MEGAMIND_SETUP_RESULT ", StringComparison.Ordinal)) last = raw;
                    var line = log.Write(raw);
                    BeginInvoke((Action)(() =>
                    {
                        AppendDetail(line);
                        if (!raw.StartsWith("MEGAMIND_SETUP_RESULT ", StringComparison.Ordinal) && line.Trim().Length > 0) step.Text = line;
                    }));
                }, code =>
                {
                    var r = Logic.ReadResult(result, last);
                    try { Directory.Delete(work, true); } catch (IOException) { }
                    BeginInvoke((Action)(() => Finished(r, code)));
                });
            }
            catch (System.ComponentModel.Win32Exception)
            {
                child = null;
                Show(ux.Get("app:no_result"));
            }
        }

        void Finished(Dictionary<string, object> r, int code)
        {
            child = null;
            if (cancelled) { Show(ux.Get("app:cancelled")); return; }
            var s = Logic.Present(r, code, mode, Contract.Platform, ux);
            log.Write("resultado: tela=" + s.Key + " saída=" + code + " outcome=" + (Json.Text(r, "outcome") ?? "-") + " code=" + (Json.Text(r, "code") ?? "-"));
            Show(s);
            if (s.AutoRecheck && rechecks < 8) { rechecks++; recheckTimer.Start(); }
            else if (!s.AutoRecheck) rechecks = 0;
        }

        /// Sign-in is its own step: mm opens the browser; its output (with the
        /// sign-in link) is never logged or shown, only kept to reopen the page.
        void RunLogin(string site)
        {
            if (!File.Exists(MmExe)) { RunAssistant(true); return; }
            string work;
            try { work = Launch.MakeWorkDir(); } catch (IOException) { Show(ux.Get("app:no_result")); return; }
            loginLink = null;
            cancelled = false;
            log.Write("entrada: iniciada");
            Show(ux.Get("app:login_running"), true);
            var c = new Child(MmExe, "login --site " + site, Launch.BaseEnvironment(Inherited(), work), work);
            child = c;
            try
            {
                c.Start(raw =>
                {
                    var u = Logic.LoginUrl(raw, site);
                    if (u == null) return;
                    BeginInvoke((Action)(() =>
                    {
                        loginLink = u;
                        foreach (Button b in buttons.Controls) if ((string)b.Tag == "reopen_browser") b.Enabled = true;
                    }));
                }, code => BeginInvoke((Action)(() =>
                {
                    try { Directory.Delete(work, true); } catch (IOException) { }
                    child = null;
                    loginLink = null;
                    log.Write("entrada: terminou com código " + code);
                    if (cancelled || code != 0) Show(ux.Get("app:login_cancelled"));
                    else RunAssistant(true);
                })));
            }
            catch (System.ComponentModel.Win32Exception)
            {
                child = null;
                Show(ux.Get("app:login_cancelled"));
            }
        }

        /// Opens only our desktop app (ProductName herdr-app at the known path),
        /// never a legacy or unknown executable.
        void OpenDesktop()
        {
            if (!File.Exists(DesktopExe) || FileVersionInfo.GetVersionInfo(DesktopExe).ProductName != "herdr-app") { Show(ux.Get("install_required")); return; }
            Process.Start(new ProcessStartInfo(DesktopExe) { UseShellExecute = true, WorkingDirectory = Path.GetDirectoryName(DesktopExe) });
            Close();
        }

        void SaveReport()
        {
            using (var d = new SaveFileDialog { FileName = "Relatorio-Instalador-Megamind.txt", Filter = "Texto|*.txt" })
            {
                if (d.ShowDialog(this) != DialogResult.OK) return;
                File.WriteAllText(d.FileName, "Instalador Megamind " + BuildInfo.Version + " (" + BuildInfo.Channel + ")\r\n" + Environment.OSVersion + "\r\n\r\n" + log.Text + "\r\n", new UTF8Encoding(false));
            }
        }

        bool ConfirmCancel()
        {
            var answer = MessageBox.Show(this, "O que já foi instalado é mantido. Você pode continuar depois abrindo o instalador de novo.", "Interromper?", MessageBoxButtons.YesNo, MessageBoxIcon.Question, MessageBoxDefaultButton.Button2);
            if (answer != DialogResult.Yes || child == null) return false;
            cancelled = true;
            child.Kill();
            return true;
        }

        protected override void OnFormClosing(FormClosingEventArgs e)
        {
            if (child != null && child.Running && !ConfirmCancel()) { e.Cancel = true; return; }
            base.OnFormClosing(e);
        }
    }
}
