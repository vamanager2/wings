; VAManager 2.0 Node for Windows (Inno Setup 6).
;
;   iscc /DEdition=cloud|selfhosted /DAppVersion=2.0.0 /DStage=<dir> VAManager2Node.iss
;
; <Stage> holds vamanager2-node-svc.exe, vamanager2-tray.exe, vamanager2-rootfs.tar.gz
; and linux\ (vamanager2-node for this edition, vamanager2-fetch-agents.sh,
; vamanager2-node.service). Add /DSign with /Ssigntool=... to sign setup and uninstaller.
;
; Command line: /VERYSILENT [/PANEL=https://panel.example.com]   (self-hosted)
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
MinVersion=10.0.19045
OutputDir=..\..\dist
OutputBaseFilename={#OutName}
SetupIconFile=art\app.ico
UninstallDisplayIcon={app}\app.ico
UninstallDisplayName=VAManager 2.0 Node{#EditionName}
WizardStyle=modern
WizardImageFile=art\wizard-image.bmp,art\wizard-image-200.bmp
WizardSmallImageFile=art\wizard-small.bmp,art\wizard-small-200.bmp
; The rootfs is already gzip-compressed.
Compression=lzma2/fast
SolidCompression=no
CloseApplications=force
RestartApplications=no
SetupLogging=yes
#ifdef Sign
SignTool=signtool
SignedUninstaller=yes
#endif

[Messages]
WelcomeLabel2=This installs the VAManager 2.0 Node on your computer, so your VAManager 2.0 Panel can run game servers here.%n%nIt uses Windows Subsystem for Linux (WSL 2), which Setup installs if needed (this can require a restart).

[Files]
Source: "{#Stage}\{#SvcExe}"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#Stage}\{#TrayExe}"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#Stage}\vamanager2-rootfs.tar.gz"; DestDir: "{app}"; Flags: ignoreversion
Source: "{#Stage}\linux\*"; DestDir: "{app}\linux"; Flags: ignoreversion
Source: "art\app.ico"; DestDir: "{app}"; Flags: ignoreversion

[Icons]
Name: "{autoprograms}\VAManager 2.0 Node"; Filename: "{#StatusPage}"; IconFilename: "{app}\app.ico"
Name: "{autoprograms}\VAManager 2.0 Node tray icon"; Filename: "{app}\{#TrayExe}"

[Registry]
; The tray icon starts for every user at sign-in.
Root: HKLM; Subkey: "Software\Microsoft\Windows\CurrentVersion\Run"; ValueType: string; ValueName: "VAManager2Tray"; ValueData: """{app}\{#TrayExe}"""; Flags: uninsdeletevalue

[UninstallDelete]
Type: dirifempty; Name: "{app}\linux"
Type: dirifempty; Name: "{app}"

[Code]
const
  RunOnceKey = 'Software\Microsoft\Windows\CurrentVersion\RunOnce';
  MinBuild = 19045;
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

function VirtualizationAvailable: Boolean;
var
  Locator, Service, Items, Item: Variant;
  I: Integer;
begin
  Result := True; { if WMI fails, let WSL report the problem later }
  try
    Locator := CreateOleObject('WbemScripting.SWbemLocator');
    Service := Locator.ConnectServer('.', 'root\CIMV2');
    Items := Service.ExecQuery('SELECT HypervisorPresent FROM Win32_ComputerSystem');
    for I := 0 to Items.Count - 1 do
    begin
      Item := Items.ItemIndex(I);
      if Item.HypervisorPresent then
        exit; { a hypervisor already runs, so virtualization is on }
    end;
    Items := Service.ExecQuery('SELECT VirtualizationFirmwareEnabled FROM Win32_Processor');
    for I := 0 to Items.Count - 1 do
    begin
      Item := Items.ItemIndex(I);
      if not Item.VirtualizationFirmwareEnabled then
        Result := False;
    end;
  except
    Log('virtualization check failed: ' + GetExceptionMessage);
  end;
end;

function InitializeSetup: Boolean;
var
  Ver: TWindowsVersion;
  Free, Total: Int64;
  Msg: String;
begin
  Result := True;
  GetWindowsVersionEx(Ver);
  if Ver.Build < MinBuild then
    Msg := 'VAManager 2.0 Node needs Windows 10 22H2 (build 19045) or newer. Please update Windows first.'
  else if not VirtualizationAvailable then
    Msg := 'Hardware virtualization is turned off. Turn on Intel VT-x / AMD-V (SVM) in your BIOS/UEFI settings, then run Setup again.'
  else if GetSpaceOnDisk64(ExpandConstant('{commonappdata}'), Free, Total) and (Free < Int64(MinFreeGB) * 1024 * 1024 * 1024) then
    Msg := Format('At least %d GB of free disk space is needed on the system drive for the node and its game servers.', [MinFreeGB]);
  if Msg <> '' then
  begin
    Log(Msg);
    SuppressibleMsgBox(Msg, mbCriticalError, MB_OK, IDOK);
    Result := False;
  end;
end;

{ --- WSL ------------------------------------------------------------------------------- }

function WSLReady: Boolean;
begin
  { Only the current WSL (from the Store / MSI) knows --version; the old inbox one does not. }
  Result := RunHidden(Sys('wsl.exe'), '--version') = 0;
end;

function ResumeParams: String;
var
  I: Integer;
begin
  Result := '';
  for I := 1 to ParamCount do
    if CompareText(Copy(ParamStr(I), 1, 7), '/PANEL=') <> 0 then
      Result := Result + ' "' + ParamStr(I) + '"';
  if IsSelfHosted and (PanelPage <> nil) and (Trim(PanelPage.Values[0]) <> '') then
    Result := Result + ' "/PANEL=' + Trim(PanelPage.Values[0]) + '"';
end;

function PrepareToInstall(var NeedsRestart: Boolean): String;
begin
  Result := '';
  { Upgrades: stop the running service and tray so their files can be replaced. }
  RunHidden(Sys('net.exe'), 'stop VAManager2Node');
  RunHidden(Sys('taskkill.exe'), '/IM {#TrayExe} /F');

  if not WSLReady then
  begin
    WizardForm.PreparingLabel.Caption := 'Installing Windows Subsystem for Linux...';
    RunHidden(Sys('wsl.exe'), '--install --no-distribution');
    if not WSLReady then
    begin
      { Windows features were enabled: continue after the restart. }
      RegWriteStringValue(HKLM, RunOnceKey, 'VAManager2NodeSetup', '"' + ExpandConstant('{srcexe}') + '"' + ResumeParams);
      NeedsRestart := True;
      Result := 'Windows Subsystem for Linux was installed and needs a restart. Setup continues automatically after you sign in again.';
    end;
  end;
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
    HintLabel.Caption := 'The first start can take a while. The pairing code will appear in the tray icon and at {#StatusPage}' + #13#10#13#10 +
      GetIniString('node', 'message', '', Ini);
  end;
end;

procedure StartNode;
var
  Params, Ini: String;
  Code, I: Integer;
  Progress: TOutputMarqueeProgressWizardPage;
begin
  WizardForm.StatusLabel.Caption := 'Updating Windows Subsystem for Linux...';
  RunHidden(Sys('wsl.exe'), '--update');
  RunHidden(Sys('wsl.exe'), '--set-default-version 2');

  WizardForm.StatusLabel.Caption := 'Setting up the node service...';
  Params := 'install --edition {#Edition}';
  if IsSelfHosted and (PanelPage <> nil) and (Trim(PanelPage.Values[0]) <> '') then
    Params := Params + ' --panel "' + Trim(PanelPage.Values[0]) + '"';
  Code := RunHidden(ExpandConstant('{app}\{#SvcExe}'), Params);
  if Code <> 0 then
  begin
    SuppressibleMsgBox('The node service could not be set up (error ' + IntToStr(Code) + '). See the setup log for details.', mbError, MB_OK, IDOK);
    exit;
  end;
  ExecAsOriginalUser(ExpandConstant('{app}\{#TrayExe}'), '', '', SW_SHOWNORMAL, ewNoWait, Code);
  if WizardSilent then
    exit; { the pairing code goes to %ProgramData%\VAManager2\pairing.txt }

  { First start: the service creates the WSL distro and starts the node. }
  Ini := ExpandConstant('{tmp}\node.ini');
  Progress := CreateOutputMarqueeProgressPage('Starting the node',
    'The first start sets up the node''s Linux environment. This can take a few minutes.');
  Progress.Show;
  try
    for I := 1 to 6 * 15 do { up to 15 minutes, 10 s at a time }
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

function InitializeUninstall: Boolean;
begin
  Result := True;
  PurgeData := False;
  if not UninstallSilent then
    PurgeData := MsgBox('Keep the game server data?' + #13#10#13#10 +
      'Yes: keep the servers and their worlds, so reinstalling the node brings them back.' + #13#10 +
      'No: delete all game servers and their data from this computer.',
      mbConfirmation, MB_YESNO or MB_DEFBUTTON1) = IDNO;
end;

procedure CurUninstallStepChanged(CurUninstallStep: TUninstallStep);
var
  Params: String;
begin
  if CurUninstallStep = usUninstall then
  begin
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
