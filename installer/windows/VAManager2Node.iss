; VAManager 2.0 Node for Windows (Inno Setup 6).
;
;   iscc /DEdition=cloud|selfhosted /DAppVersion=2.0.0 /DStage=<dir> VAManager2Node.iss
;
; <Stage> holds vamanager2-node.exe (the native node of this edition), vamanager2-node-svc.exe
; and vamanager2-tray.exe (installer/windows/build-stage.sh). The relay agents are not
; shipped: Setup downloads them from their official releases (pinned sha256 digests).
; Add /DSign with /Ssigntool=... to sign setup and uninstaller.
;
; No WSL, no Docker and no Hyper-V: game servers run as plain Windows processes, so this
; works on every edition of Windows 10 and 11, Home included.
;
; Command line: /VERYSILENT [/PANEL=https://panel.example.com]   (self-hosted)
; Updates from the Panel add /UPDATE=1 (the service runs Setup; see internal/nodeupdate).
; The pairing code is then in %ProgramData%\VAManager2\pairing.txt.

#ifndef Edition
  #define Edition "cloud"
#endif
#ifndef AppVersion
  #define AppVersion "0.0.0-dev"
#endif
#ifndef Stage
  #define Stage "..\..\dist\windows-" + Edition
#endif

#if Edition == "cloud"
  #define AppGuid "{{6C1F4B0E-6E43-4A39-9C5B-2F7D2E0B9A11}"
  #define OutName "VAManager2-Node-Setup-" + AppVersion
  #define EditionName ""
#elif Edition == "selfhosted"
  #define AppGuid "{{B7A0E9D2-3C55-4F0B-8E7A-91D64C3F5E22}"
  #define OutName "VAManager2-Node-Setup-SelfHosted-" + AppVersion
  #define EditionName " (self-hosted)"
#else
  #error Edition must be cloud or selfhosted
#endif

#define SvcExe "vamanager2-node-svc.exe"
#define NodeExe "vamanager2-node.exe"
#define TrayExe "vamanager2-tray.exe"
#define StatusPage "http://127.0.0.1:8098/"

[Setup]
AppId={#AppGuid}
AppName=VAManager 2.0 Node
AppVerName=VAManager 2.0 Node{#EditionName} {#AppVersion}
AppVersion={#AppVersion}
AppPublisher=VAManager
VersionInfoVersion=0.0.0.0
DefaultDirName={autopf}\VAManager 2.0 Node
DisableDirPage=auto
DisableProgramGroupPage=yes
DisableReadyPage=yes
PrivilegesRequired=admin
ArchitecturesAllowed=x64compatible
ArchitecturesInstallIn64BitMode=x64compatible
MinVersion=10.0.17763
OutputDir=..\..\dist
OutputBaseFilename={#OutName}
SetupIconFile=art\app.ico
UninstallDisplayIcon={app}\app.ico
UninstallDisplayName=VAManager 2.0 Node{#EditionName}
WizardStyle=modern
WizardImageFile=art\wizard-image.bmp,art\wizard-image-200.bmp
WizardSmallImageFile=art\wizard-small.bmp,art\wizard-small-200.bmp
Compression=lzma2/max
SolidCompression=yes
CloseApplications=force
RestartApplications=no
SetupLogging=yes
#ifdef Sign
SignTool=signtool
SignedUninstaller=yes
#endif

[Messages]
WelcomeLabel2=This installs the VAManager 2.0 Node on your computer, so your VAManager 2.0 Panel can run game servers here.%n%nThe game servers run as normal Windows programs, each under its own restricted account. Nothing else is needed: no WSL, no Docker and no restart.

[Files]
Source: "{#Stage}\{#NodeExe}"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#Stage}\{#SvcExe}"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#Stage}\{#TrayExe}"; DestDir: "{app}"; Flags: ignoreversion
Source: "art\app.ico"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{autoprograms}\VAManager 2.0 Node"; Filename: "{#StatusPage}"; IconFilename: "{app}\app.ico"
Name: "{autoprograms}\VAManager 2.0 Node tray icon"; Filename: "{app}\{#TrayExe}"

[Registry]
; The tray icon starts for every user at sign-in.
Root: HKLM; Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueType: string; ValueName: "VAManager2Tray"; ValueData: """{app}\{#TrayExe}"""; Flags: uninsdeletevalue

[InstallDelete]
; Left by the WSL-based node of earlier 2.0 builds.
Type: files; Name: "{app}\vamanager2-rootfs.tar.gz"
Type: filesandordirs; Name: "{app}\linux"

[UninstallDelete]
; The relay agents Setup downloaded.
Type: filesandordirs; Name: "{app}\agents"
Type: dirifempty; Name: "{app}"

[Code]
const
  RunOnceKey = 'Software\Microsoft\Windows\CurrentVersion\RunOnce';
  MinBuild = 17763;
  MinFreeGB = 10;

var
  PanelPage: TInputQueryWizardPage;
  DonePage: TWizardPage;
  CodeLabel, CodeCaption, HintLabel: TNewStaticText;
  CopyButton, PanelButton, PlayitButton, SetupButton: TNewButton;
  NodeCode, NodePanel, NodePhase: String;
  PurgeData: Boolean;

function IsSelfHosted: Boolean;
begin
  Result := '{#Edition}' = 'selfhosted';
end;

(* Only for programs that also exist in SysWOW64 (net.exe, taskkill.exe...). Setup is a
   32-bit program, and Inno Setup 7's Exec does not turn off file system redirection, so
   System32\wsl.exe and other 64-bit-only programs are "not found" (Inno Setup 6 found
   them). Anything else is run through the node's own 64-bit programs in the app folder. *)
function Sys(const Exe: String): String;
begin
  Result := ExpandConstant('{sys}\') + Exe;
end;

function RunHidden(const Exe, Params: String): Integer;
begin
  if not Exec(Exe, Params, '', SW_HIDE, ewWaitUntilTerminated, Result) then
    Result := -1;
  Log(Format('%s %s -> %d', [Exe, Params, Result]));
end;

{ --- pre-checks ------------------------------------------------------------------------ }

function InitializeSetup: Boolean;
var
  Ver: TWindowsVersion;
  Free, Total: Int64;
  Msg: String;
begin
  Result := True;
  GetWindowsVersionEx(Ver);
  if Ver.Build < MinBuild then
    Msg := 'VAManager 2.0 Node needs Windows 10 version 1809 or newer. Please update Windows first.'
  else if GetSpaceOnDisk64(ExpandConstant('{commonappdata}'), Free, Total) and (Free < Int64(MinFreeGB) * 1024 * 1024 * 1024) then
    Msg := Format('At least %d GB of free disk space is needed on the system drive for the node and its game servers.', [MinFreeGB]);
  if Msg <> '' then
  begin
    Log(Msg);
    SuppressibleMsgBox(Msg, mbCriticalError, MB_OK, IDOK);
    Result := False;
  end;
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
begin
  Result := '';
  { Upgrades: stop the running service and tray so their files can be replaced. }
  RunHidden(Sys('net.exe'), 'stop VAManager2Node');
  RunHidden(Sys('taskkill.exe'), '/IM {#TrayExe} /F');
end;

{ --- pages ----------------------------------------------------------------------------- }

procedure InitializeWizard;
begin
  if IsSelfHosted then
  begin
    PanelPage := CreateInputQueryPage(wpWelcome, 'Your Panel',
      'Which VAManager 2.0 Panel should this node pair with?',
      'Enter your Panel''s address, for example https://panel.example.com. ' +
      'You can leave it empty and enter it later on the node''s setup page.');
    PanelPage.Add('Panel address (optional):', False);
    PanelPage.Values[0] := ExpandConstant('{param:PANEL|}');
  end;

  DonePage := CreateCustomPage(wpInstalling, 'Pair this node', 'The node is installed and running.');
  CodeCaption := TNewStaticText.Create(DonePage);
  CodeCaption.Parent := DonePage.Surface;
  CodeCaption.Caption := 'Pairing code';

  CodeLabel := TNewStaticText.Create(DonePage);
  CodeLabel.Parent := DonePage.Surface;
  CodeLabel.Top := CodeCaption.Top + ScaleY(20);
  CodeLabel.Font.Name := 'Consolas';
  CodeLabel.Font.Size := 32;
  CodeLabel.Font.Style := [fsBold];
  CodeLabel.Font.Color := $46B56F; { BGR of the accent #6fb546 }
  CodeLabel.Caption := '...';

  CopyButton := TNewButton.Create(DonePage);
  CopyButton.Parent := DonePage.Surface;
  CopyButton.Top := CodeLabel.Top + ScaleY(64);
  CopyButton.Width := ScaleX(90);
  CopyButton.Height := WizardForm.NextButton.Height;
  CopyButton.Caption := '&Copy';

  PanelButton := TNewButton.Create(DonePage);
  PanelButton.Parent := DonePage.Surface;
  PanelButton.Top := CopyButton.Top;
  PanelButton.Left := CopyButton.Left + CopyButton.Width + ScaleX(8);
  PanelButton.Width := ScaleX(110);
  PanelButton.Height := CopyButton.Height;
  PanelButton.Caption := 'Open &Panel';

  PlayitButton := TNewButton.Create(DonePage);
  PlayitButton.Parent := DonePage.Surface;
  PlayitButton.Top := CopyButton.Top;
  PlayitButton.Left := PanelButton.Left + PanelButton.Width + ScaleX(8);
  PlayitButton.Width := ScaleX(110);
  PlayitButton.Height := CopyButton.Height;
  PlayitButton.Caption := 'Link p&layit';

  SetupButton := TNewButton.Create(DonePage);
  SetupButton.Parent := DonePage.Surface;
  SetupButton.Top := CopyButton.Top;
  SetupButton.Left := CopyButton.Left + CopyButton.Width + ScaleX(8);
  SetupButton.Width := ScaleX(110);
  SetupButton.Height := CopyButton.Height;
  SetupButton.Caption := 'Open &Setup';
  SetupButton.Visible := False;

  HintLabel := TNewStaticText.Create(DonePage);
  HintLabel.Parent := DonePage.Surface;
  HintLabel.Top := CopyButton.Top + CopyButton.Height + ScaleY(16);
  HintLabel.Width := DonePage.SurfaceWidth;
  HintLabel.AutoSize := False;
  HintLabel.Height := ScaleY(90);
  HintLabel.WordWrap := True;
end;

function ShouldSkipPage(PageID: Integer): Boolean;
begin
  Result := (DonePage <> nil) and (PageID = DonePage.ID) and WizardSilent;
end;

function NextButtonClick(CurPageID: Integer): Boolean;
var
  V: String;
begin
  Result := True;
  if IsSelfHosted and (PanelPage <> nil) and (CurPageID = PanelPage.ID) then
  begin
    V := Trim(PanelPage.Values[0]);
    if (V <> '') and (CompareText(Copy(V, 1, 8), 'https://') <> 0) and (CompareText(Copy(V, 1, 7), 'http://') <> 0) then
    begin
      MsgBox('The Panel address must start with https:// (or http://).', mbError, MB_OK);
      Result := False;
    end;
  end;
end;

{ --- install ---------------------------------------------------------------------------- }

procedure OpenURL(const URL: String);
var
  Code: Integer;
begin
  ShellExec('open', URL, '', '', SW_SHOWNORMAL, ewNoWait, Code);
end;

procedure CopyClicked(Sender: TObject);
begin
  { Codes are A-Z, 0-9 and '-', safe on a command line. }
  RunHidden(ExpandConstant('{cmd}'), '/c "echo|set /p=' + NodeCode + '|clip"');
  CopyButton.Caption := 'Copied';
end;

procedure PanelClicked(Sender: TObject);
begin
  OpenURL(NodePanel + '/nodes');
end;

procedure SetupClicked(Sender: TObject);
begin
  OpenURL('{#StatusPage}setup');
end;

procedure ShowResult(const Ini: String);
var
  Ready: Boolean;
begin
  Ready := GetIniString('node', 'ready', '0', Ini) = '1';
  NodePhase := GetIniString('node', 'node_phase', '', Ini);
  NodePanel := GetIniString('node', 'panel_url', '', Ini);
  CopyButton.OnClick := @CopyClicked;
  PanelButton.OnClick := @PanelClicked;
  PlayitButton.OnClick := @PanelClicked;
  SetupButton.OnClick := @SetupClicked;
  PanelButton.Visible := NodePanel <> '';
  PlayitButton.Visible := NodePanel <> '';

  if Ready and (NodePhase = 'pairing') then
  begin
    NodeCode := GetIniString('node', 'pairing_code', '', Ini);
    CodeLabel.Caption := NodeCode;
    HintLabel.Caption := 'Enter this code in your Panel under Nodes > Add node. ' +
      'To let players join without opening router ports, use Link playit after pairing (on the node''s page in the Panel).' + #13#10#13#10 +
      'The code is also shown by the tray icon and at {#StatusPage}';
  end
  else if Ready and (NodePhase = 'setup') then
  begin
    NodeCode := GetIniString('node', 'setup_code', '', Ini);
    CodeCaption.Caption := 'Setup code';
    CodeLabel.Caption := NodeCode;
    SetupButton.Visible := True;
    PanelButton.Visible := False;
    PlayitButton.Visible := False;
    HintLabel.Caption := 'This node does not know your Panel yet. Click Open Setup, enter this setup code and your Panel''s address; ' +
      'the node then shows a pairing code.';
  end
  else if Ready then
  begin
    DonePage.Description := 'The node is paired with your Panel and running.';
    CodeCaption.Caption := '';
    CodeLabel.Caption := 'Paired';
    CopyButton.Visible := False;
    HintLabel.Caption := 'Your game servers on this node are managed from the Panel.';
  end
  else
  begin
    DonePage.Description := 'The node is still starting.';
    CodeCaption.Caption := '';
    CodeLabel.Caption := '';
    CopyButton.Visible := False;
    HintLabel.Caption := 'The pairing code will appear in the tray icon and at {#StatusPage}' + #13#10#13#10 +
      GetIniString('node', 'message', '', Ini);
  end;
end;

procedure StartNode;
var
  Params, Ini: String;
  Code, I: Integer;
  Progress: TOutputMarqueeProgressWizardPage;
begin
  { Without the relay agents the node still runs (Direct mode); the service tries again
    later, so a download problem does not stop Setup. }
  WizardForm.StatusLabel.Caption := 'Downloading the relay agents (playit.gg, Pangolin)...';
  RunHidden(ExpandConstant('{app}\{#SvcExe}'), 'fetch-agents');

  { An earlier node that ran in WSL is moved over first, with its game servers. }
  WizardForm.StatusLabel.Caption := 'Setting up the node service (moving game servers from WSL, if any, can take a while)...';
  Params := 'install --edition {#Edition}';
  if IsSelfHosted and (PanelPage <> nil) and (Trim(PanelPage.Values[0]) <> '') then
    Params := Params + ' --panel "' + Trim(PanelPage.Values[0]) + '"';
  Code := RunHidden(ExpandConstant('{app}\{#SvcExe}'), Params);
  if Code <> 0 then
  begin
    SuppressibleMsgBox('The node service could not be set up (error ' + IntToStr(Code) + ').' + #13#10#13#10 +
      'What went wrong is in ' + ExpandConstant('{commonappdata}') + '\VAManager2\logs\setup.log. Run Setup again to retry.', mbError, MB_OK, IDOK);
    exit;
  end;
  { An update from the Panel runs as SYSTEM, where the tray icon would be invisible: the
    new service starts it in the signed-in user's session instead. }
  if ExpandConstant('{param:UPDATE|0}') <> '1' then
    ExecAsOriginalUser(ExpandConstant('{app}\{#TrayExe}'), '', '', SW_SHOWNORMAL, ewNoWait, Code);
  if WizardSilent then
    exit; { the pairing code goes to %ProgramData%\VAManager2\pairing.txt }

  Ini := ExpandConstant('{tmp}\node.ini');
  Progress := CreateOutputMarqueeProgressPage('Starting the node', 'This takes a few seconds.');
  Progress.Show;
  try
    for I := 1 to 6 * 3 do { up to 3 minutes, 10 s at a time }
    begin
      Progress.Animate;
      RunHidden(ExpandConstant('{app}\{#SvcExe}'), 'wait --timeout 10s --ini "' + Ini + '"');
      if GetIniString('node', 'ready', '0', Ini) = '1' then
        break;
    end;
  finally
    Progress.Hide;
  end;
  ShowResult(Ini);
end;

procedure CurStepChanged(CurStep: TSetupStep);
begin
  if CurStep = ssPostInstall then
  begin
    RegDeleteValue(HKLM, RunOnceKey, 'VAManager2NodeSetup');
    StartNode;
  end;
end;

{ --- uninstall -------------------------------------------------------------------------- }

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
var
  Params: String;
begin
  if CurUninstallStep = usUninstall then
  begin
    { Asked here, after the uninstaller's "Are you sure you want to remove...?", so nobody is asked
      about deleting data before they have confirmed the uninstall. Silent uninstalls keep it. }
    PurgeData := False;
    if not UninstallSilent then
      PurgeData := MsgBox('Keep the game server data?' + #13#10#13#10 +
        'Yes: keep the servers and their worlds, so reinstalling the node brings them back.' + #13#10 +
        'No: delete all game servers and their data from this computer.',
        mbConfirmation, MB_YESNO or MB_DEFBUTTON1) = IDNO;
    RunHidden(Sys('taskkill.exe'), '/IM {#TrayExe} /F');
    Params := 'uninstall';
    if PurgeData then
      Params := Params + ' --purge';
    UninstallProgressForm.StatusLabel.Caption := 'Removing the node from your Panel and stopping it...';
    if RunHidden(ExpandConstant('{app}\{#SvcExe}'), Params) <> 0 then
      if not UninstallSilent then
        MsgBox('The node could not be removed from your Panel automatically. Remove it there under Nodes.', mbInformation, MB_OK);
  end;
end;
