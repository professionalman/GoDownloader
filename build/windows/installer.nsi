; GoDownloader installer for Windows (NSIS).
;
; Switches: /S installs without a window, /D=<folder> chooses the folder (must come last), /ALLOWDOWNGRADE replaces a
; newer version without asking.
; Exit codes: 0 installed, 1 cancelled, 2 refused (GoDownloader is running, the WebView2 Runtime is missing, or Windows
; is not 64-bit), 3 a newer version is installed, 4 GoDownloader.exe could not be replaced. Unless it is 0, the
; installed version still works.

Unicode true

!include "MUI2.nsh"
!include "x64.nsh"
!include "LogicLib.nsh"
!include "FileFunc.nsh"
!include "WordFunc.nsh"

; Written by: go run ./tools/release setversion
!define APP_VERSION "0.9.12"

!define MSG_RUNNING "GoDownloader is still running. Right-click its icon next to the clock and choose Quit, then press Retry."

; BIN_DIR must be given explicitly (makensis /DBIN_DIR=<absolute output directory>). There is deliberately no default:
; a fallback directory could package a stale executable and overwrite an unrelated installer.
!ifndef BIN_DIR
    !error "BIN_DIR is not defined: run makensis /DBIN_DIR=<output directory> (see build/windows/package-installer.ps1)"
!endif

Name "GoDownloader"
OutFile "${BIN_DIR}\GoDownloader-0.9.12-beta-windows-amd64-setup.exe"
InstallDir "$LOCALAPPDATA\Programs\GoDownloader"
InstallDirRegKey HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GoDownloader" "InstallLocation"
RequestExecutionLevel user

VIProductVersion "${APP_VERSION}.0"
VIAddVersionKey "ProductName" "GoDownloader"
VIAddVersionKey "ProductVersion" "${APP_VERSION}"
VIAddVersionKey "FileVersion" "${APP_VERSION}.0"
VIAddVersionKey "FileDescription" "GoDownloader Setup"
VIAddVersionKey "LegalCopyright" "${U+00A9} 2026 GoDownloader"

!define MUI_ICON "icon.ico"
!define MUI_UNICON "icon.ico"
!define MUI_ABORTWARNING

!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_INSTFILES
!define MUI_FINISHPAGE_RUN "$INSTDIR\GoDownloader.exe"
!define MUI_FINISHPAGE_RUN_TEXT "Start GoDownloader"
!insertmacro MUI_PAGE_FINISH

!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES

!insertmacro MUI_LANGUAGE "English"

Function .onInit
    SetShellVarContext current

    ; 1. Require 64-bit Windows
    ${IfNot} ${RunningX64}
        MessageBox MB_ICONSTOP|MB_OK "GoDownloader needs 64-bit Windows." /SD IDOK
        Abort
    ${EndIf}

    ; 2. Check for WebView2 Evergreen runtime
    Call CheckWebView2
    Pop $0
    ${If} $0 != "1"
        MessageBox MB_ICONSTOP|MB_OK "GoDownloader needs the Microsoft Edge WebView2 Runtime, but it was not found on this computer.$\r$\n$\r$\nInstall the Evergreen WebView2 Runtime from Microsoft (https://developer.microsoft.com/microsoft-edge/webview2/), then run setup again." /SD IDOK
        Abort
    ${EndIf}

    ; 3. Check for running GoDownloader core via exclusive lock
check_running:
    Call CheckRunningCore
    Pop $0
    ${If} $0 == "1"
        MessageBox MB_ICONEXCLAMATION|MB_RETRYCANCEL "${MSG_RUNNING}" /SD IDCANCEL IDRETRY check_running
        Abort
    ${EndIf}
FunctionEnd

Function CheckWebView2
    ; Microsoft-documented detection ("Detect if a WebView2 Runtime is already installed"): the Evergreen
    ; WebView2 Runtime is installed when the `pv` (REG_SZ) value of its EdgeUpdate client key
    ; {F3017226-FE2A-4295-8BDF-00C3A9A7E4C5} holds a version other than empty or 0.0.0.0, either per-machine
    ; (HKLM through the 32-bit registry view: WOW6432Node on 64-bit Windows, the native key on 32-bit Windows)
    ; or per-user (HKCU). No minimum version is checked.
    SetRegView 32
    ReadRegStr $1 HKLM "SOFTWARE\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}" "pv"
    SetRegView default
    ${If} $1 != ""
    ${AndIf} $1 != "0.0.0.0"
        Push "1"
        Return
    ${EndIf}

    ReadRegStr $1 HKCU "Software\Microsoft\EdgeUpdate\Clients\{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}" "pv"
    ${If} $1 != ""
    ${AndIf} $1 != "0.0.0.0"
        Push "1"
        Return
    ${EndIf}

    Push "0"
FunctionEnd

Function CheckRunningCore
    ; If lock file exists, attempt exclusive write open
    IfFileExists "$APPDATA\GoDownloader\downloader.db.runtime.lock" 0 lock_not_found
    ClearErrors
    FileOpen $0 "$APPDATA\GoDownloader\downloader.db.runtime.lock" "w"
    IfErrors lock_held
    FileClose $0
    Push "0"
    Return
lock_held:
    Push "1"
    Return
lock_not_found:
    Push "0"
FunctionEnd

; Ends the installation when the program in $INSTDIR is newer than this one, unless the user wants the older one. The
; version is read from the file: a rolled back update restores the program, but not the registry.
Function RefuseDowngrade
    ClearErrors
    GetDLLVersion "$INSTDIR\GoDownloader.exe" $R0 $R1
    IfErrors done ; not installed, or not a program with a version
    IntOp $R2 $R0 >> 16
    IntOp $R3 $R0 & 0xFFFF
    IntOp $R4 $R1 >> 16
    IntOp $R5 $R1 & 0xFFFF
    ${VersionCompare} "$R2.$R3.$R4.$R5" "${APP_VERSION}.0" $R6
    ${If} $R6 != 1
        Goto done
    ${EndIf}

    ${GetParameters} $R7
    ClearErrors
    ${GetOptions} $R7 "/ALLOWDOWNGRADE" $R8
    IfErrors 0 done

    MessageBox MB_ICONQUESTION|MB_YESNO|MB_DEFBUTTON2 "A newer version of GoDownloader ($R2.$R3.$R4) is installed. Install the older version ${APP_VERSION} anyway?" /SD IDNO IDYES done
    SetErrorLevel 3
    Quit
done:
    ClearErrors
FunctionEnd

; Puts GoDownloader.exe.new in the place of GoDownloader.exe in one step, so that a complete program is there at every
; moment, also after a power cut. A virus scanner may hold the new file for a moment, so it is tried for ten seconds.
Function ReplaceProgram
    StrCpy $R0 "$INSTDIR\GoDownloader.exe.new"
    StrCpy $R1 "$INSTDIR\GoDownloader.exe"
    StrCpy $R2 0

    ; The content must be on the disk before the name changes. (GENERIC_WRITE, FILE_SHARE_READ, OPEN_EXISTING)
    System::Call 'kernel32::CreateFile(t R0, i 0x40000000, i 1, p 0, i 3, i 0, p 0) p .R3'
    ${If} $R3 P<> -1
        System::Call 'kernel32::FlushFileBuffers(p R3)'
        System::Call 'kernel32::CloseHandle(p R3)'
    ${EndIf}

    ${Do}
        ; MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH
        System::Call 'kernel32::MoveFileEx(t R0, t R1, i 9) i .R4'
        ${If} $R4 != 0
            Return
        ${EndIf}
        IntOp $R2 $R2 + 1
        ${If} $R2 >= 20
            ${ExitDo}
        ${EndIf}
        Sleep 500
    ${Loop}

    Delete "$R0"
    MessageBox MB_ICONSTOP|MB_OK "GoDownloader.exe could not be replaced. Your installed version has not been changed.$\r$\n$\r$\nClose GoDownloader if it is running, then run setup again." /SD IDOK
    SetErrorLevel 4
    Quit
FunctionEnd

Section "Install" SecInstall
    SetShellVarContext current
    Call RefuseDowngrade
    SetOutPath "$INSTDIR"

    ; Nothing else is changed before the program is in place. If the drive is full, NSIS ends here with exit code 2.
    Delete "$INSTDIR\GoDownloader.exe.new"
    File "/oname=GoDownloader.exe.new" "${BIN_DIR}\GoDownloader.exe"
    Call ReplaceProgram

    ; Generate uninstaller
    WriteUninstaller "$INSTDIR\Uninstall.exe"

    ; Create Start Menu shortcut
    CreateDirectory "$SMPROGRAMS\GoDownloader"
    CreateShortcut "$SMPROGRAMS\GoDownloader\GoDownloader.lnk" "$INSTDIR\GoDownloader.exe" "" "$INSTDIR\GoDownloader.exe" 0

    ; Register uninstall entry in HKCU
    WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GoDownloader" "DisplayName" "GoDownloader"
    WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GoDownloader" "DisplayVersion" "${APP_VERSION}"
    WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GoDownloader" "Publisher" "GoDownloader"
    WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GoDownloader" "InstallLocation" "$INSTDIR"
    WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GoDownloader" "UninstallString" '"$INSTDIR\Uninstall.exe"'
    WriteRegStr HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GoDownloader" "DisplayIcon" "$INSTDIR\GoDownloader.exe,0"
    WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GoDownloader" "NoModify" 1
    WriteRegDWORD HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GoDownloader" "NoRepair" 1
SectionEnd

Function un.onInit
    SetShellVarContext current

    ; Check if running core is holding the runtime lock
un_check_running:
    IfFileExists "$APPDATA\GoDownloader\downloader.db.runtime.lock" 0 un_lock_not_found
    ClearErrors
    FileOpen $0 "$APPDATA\GoDownloader\downloader.db.runtime.lock" "w"
    IfErrors un_lock_held
    FileClose $0
    Return
un_lock_held:
    MessageBox MB_ICONEXCLAMATION|MB_RETRYCANCEL "${MSG_RUNNING}" /SD IDCANCEL IDRETRY un_check_running
    Abort
un_lock_not_found:
FunctionEnd

; Removes the profile of WebView2, which draws the window. Wails names its folder after the program. WebView2 may still be
; closing its files for a moment after the program has ended, so it is tried for five seconds.
Function un.RemoveWebViewProfile
    ${For} $R0 1 10
        RMDir /r "$APPDATA\GoDownloader.exe\EBWebView"
        ${IfNot} ${FileExists} "$APPDATA\GoDownloader.exe\EBWebView\*.*"
            ${ExitFor}
        ${EndIf}
        Sleep 500
    ${Next}
    RMDir "$APPDATA\GoDownloader.exe" ; only when nothing else is in it
FunctionEnd

; Removes the entry that tells a browser where GoDownloader is, unless it belongs to something else.
!macro un.DisconnectBrowser KEY
    ReadRegStr $0 HKCU "${KEY}\com.godownloader.browser" ""
    ${If} $0 == "$APPDATA\GoDownloader\browser\com.godownloader.browser.json"
        DeleteRegKey HKCU "${KEY}\com.godownloader.browser"
    ${EndIf}
!macroend

Section "Uninstall"
    SetShellVarContext current

    ; 1. Remove binaries
    Delete "$INSTDIR\GoDownloader.exe"
    Delete "$INSTDIR\GoDownloader.exe.new" ; left behind by an interrupted installation
    Delete "$INSTDIR\GoDownloader.exe.tmp" ; left behind by an interrupted rollback
    Delete "$INSTDIR\Uninstall.exe"
    RMDir "$INSTDIR"

    ; 2. Remove shortcuts
    Delete "$SMPROGRAMS\GoDownloader\GoDownloader.lnk"
    RMDir "$SMPROGRAMS\GoDownloader"

    ; 3. Clean stale autostart value ONLY if it references the uninstalled binary
    ReadRegStr $0 HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "godownloader"
    ${If} $0 != ""
        ; Check if the Run entry corresponds to this installed executable path
        ${If} $0 == '"$INSTDIR\GoDownloader.exe" --background'
            DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "godownloader"
        ${ElseIf} $0 == '$INSTDIR\GoDownloader.exe --background'
            DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "godownloader"
        ${ElseIf} $0 == '"$INSTDIR\GoDownloader.exe"'
            DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "godownloader"
        ${ElseIf} $0 == '$INSTDIR\GoDownloader.exe'
            DeleteRegValue HKCU "Software\Microsoft\Windows\CurrentVersion\Run" "godownloader"
        ${EndIf}
    ${EndIf}

    ; 4. End the connection to the browsers (internal/browserhost/integration.go). The folder of the extension stays with
    ; the user's data: a browser that still has the extension would complain about missing files.
    !insertmacro un.DisconnectBrowser "Software\Google\Chrome\NativeMessagingHosts"
    !insertmacro un.DisconnectBrowser "Software\Microsoft\Edge\NativeMessagingHosts"
    !insertmacro un.DisconnectBrowser "Software\Chromium\NativeMessagingHosts"
    Delete "$APPDATA\GoDownloader\browser\com.godownloader.browser.json"

    ; 5. Remove the sender of notifications (internal/toast)
    DeleteRegKey HKCU "Software\Classes\AppUserModelId\GoDownloader"

    ; 6. Remove what the window stored. Setup never starts the uninstaller, so an update keeps it.
    Call un.RemoveWebViewProfile

    ; 7. Remove uninstall registry entry
    DeleteRegKey HKCU "Software\Microsoft\Windows\CurrentVersion\Uninstall\GoDownloader"

    ; NOTE: %APPDATA%\GoDownloader and user download destinations are strictly PRESERVED!
SectionEnd
