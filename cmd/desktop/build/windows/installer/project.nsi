; Based on the Wails v2.12.0 default installer (MIT).
; See licenses/Wails-MIT.txt. Local change: install the notice/source bundle.
Unicode true

####
## Please note: Template replacements don't work in this file. They are provided with default defines like
## mentioned underneath.
## If the keyword is not defined, "wails_tools.nsh" will populate them with the values from ProjectInfo.
## If they are defined here, "wails_tools.nsh" will not touch them. This allows to use this project.nsi manually
## from outside of Wails for debugging and development of the installer.
##
## For development first make a wails nsis build to populate the "wails_tools.nsh":
## > wails build --target windows/amd64 --nsis
## Then you can call makensis on this file with specifying the path to your binary:
## For a AMD64 only installer:
## > makensis -DARG_WAILS_AMD64_BINARY=..\..\bin\app.exe
## For a ARM64 only installer:
## > makensis -DARG_WAILS_ARM64_BINARY=..\..\bin\app.exe
## For a installer with both architectures:
## > makensis -DARG_WAILS_AMD64_BINARY=..\..\bin\app-amd64.exe -DARG_WAILS_ARM64_BINARY=..\..\bin\app-arm64.exe
####
## The following information is taken from the ProjectInfo file, but they can be overwritten here.
####
## !define INFO_PROJECTNAME    "MyProject" # Default "{{.Name}}"
## !define INFO_COMPANYNAME    "MyCompany" # Default "{{.Info.CompanyName}}"
## !define INFO_PRODUCTNAME    "MyProduct" # Default "{{.Info.ProductName}}"
## !define INFO_PRODUCTVERSION "1.0.0"     # Default "{{.Info.ProductVersion}}"
## !define INFO_COPYRIGHT      "Copyright" # Default "{{.Info.Copyright}}"
###
## !define PRODUCT_EXECUTABLE  "Application.exe"      # Default "${INFO_PROJECTNAME}.exe"
## !define UNINST_KEY_NAME     "UninstKeyInRegistry"  # Default "${INFO_COMPANYNAME}${INFO_PRODUCTNAME}"
####
## !define REQUEST_EXECUTION_LEVEL "admin"            # Default "admin"  see also https://nsis.sourceforge.io/Docs/Chapter4.html
####
## Include the wails tools
####
!include "wails_tools.nsh"

# The version information for this two must consist of 4 parts
VIProductVersion "${INFO_PRODUCTVERSION}.0"
VIFileVersion    "${INFO_PRODUCTVERSION}.0"

VIAddVersionKey "CompanyName"     "${INFO_COMPANYNAME}"
VIAddVersionKey "FileDescription" "${INFO_PRODUCTNAME} Installer"
VIAddVersionKey "ProductVersion"  "${INFO_PRODUCTVERSION}"
VIAddVersionKey "FileVersion"     "${INFO_PRODUCTVERSION}"
VIAddVersionKey "LegalCopyright"  "${INFO_COPYRIGHT}"
VIAddVersionKey "ProductName"     "${INFO_PRODUCTNAME}"

# Enable HiDPI support. https://nsis.sourceforge.io/Reference/ManifestDPIAware
ManifestDPIAware true

!include "MUI.nsh"

!define MUI_ICON "..\icon.ico"
!define MUI_UNICON "..\icon.ico"
# !define MUI_WELCOMEFINISHPAGE_BITMAP "resources\leftimage.bmp" #Include this to add a bitmap on the left side of the Welcome Page. Must be a size of 164x314
!define MUI_FINISHPAGE_NOAUTOCLOSE # Wait on the INSTFILES page so the user can take a look into the details of the installation steps
!define MUI_ABORTWARNING # This will warn the user if they exit from the installer.

!insertmacro MUI_PAGE_WELCOME # Welcome to the installer page.
# !insertmacro MUI_PAGE_LICENSE "resources\eula.txt" # Adds a EULA page to the installer
!insertmacro MUI_PAGE_DIRECTORY # In which folder install page.
!insertmacro MUI_PAGE_INSTFILES # Installing page.
!insertmacro MUI_PAGE_FINISH # Finished installation page.

!insertmacro MUI_UNPAGE_INSTFILES # Uinstalling page

!insertmacro MUI_LANGUAGE "English" # Set the Language of the installer

## The following two statements can be used to sign the installer and the uninstaller. The path to the binaries are provided in %1
#!uninstfinalize 'signtool --file "%1"'
#!finalize 'signtool --file "%1"'

Name "${INFO_PRODUCTNAME}"
; Output name is overridable (makensis -DOUTNAME=xxx) so a rebuild can still
; produce a package when the previous one is held open by Defender or a stale
; process. The default name is unchanged, so build-desktop.ps1 needs no edit.
!ifndef OUTNAME
    !define OUTNAME "${INFO_PROJECTNAME}-${ARCH}-installer.exe"
!endif
OutFile "..\..\bin\${OUTNAME}" # Name of the installer's file.
InstallDir "D:\Program Files (x86)\${INFO_COMPANYNAME}\${INFO_PRODUCTNAME}" # Default installing folder; falls back to $PROGRAMFILES64 in .onInit when drive D: is absent.
ShowInstDetails show # This will always show the installation details.

Function .onInit
   !insertmacro wails.checkArchitecture
   ; Fall back to the system program files folder when drive D: is unavailable,
   ; so this installer still works on machines without a D: volume.
   IfFileExists "D:\*.*" +2 0
   StrCpy $INSTDIR "$PROGRAMFILES64\${INFO_COMPANYNAME}\${INFO_PRODUCTNAME}"
FunctionEnd

Section
    !insertmacro wails.setShellContext

    !insertmacro wails.webview2runtime

    SetOutPath $INSTDIR

    !insertmacro wails.files

    ; --- Local patch: runtime resource bundle ------------------------------
    ; WeKnora desktop is not self-contained: the embedded Gin backend serves
    ; the SPA from ./web and needs ./config, ./migrations and ./.env next to
    ; the executable. Paths are relative to cmd/desktop/build/windows/installer.
    SetOutPath "$INSTDIR\config"
    File /r "..\..\..\..\..\config\*"
    SetOutPath "$INSTDIR\migrations"
    File /r "..\..\..\..\..\migrations\*"
    SetOutPath $INSTDIR
    !if /FileExists "..\..\..\..\..\web\index.html"
        SetOutPath "$INSTDIR\web"
        File /r "..\..\..\..\..\web\*"
        SetOutPath $INSTDIR
    !endif
    ; --- Local patch: config template ---------------------------------------
    ; Ship .env.lite.dist (no keys / email / developer absolute paths) and
    ; rename it to .env.lite. The repo-root .env.lite is a developer config and
    ; must never be packaged: it carries paths like LOG_PATH=E:\workspace\...,
    ; which silently loses every main-process log on an installed machine.
    ; Upgrades must NOT overwrite an existing .env.lite: it can hold keys that
    ; were generated on first install, and replacing them would make stored
    ; encrypted credentials unreadable.
    !if /FileExists "..\..\..\..\..\.env.lite.dist"
        SetOutPath $INSTDIR
        IfFileExists "$INSTDIR\.env.lite" env_lite_kept 0
        File /oname=.env.lite "..\..\..\..\..\.env.lite.dist"
        Goto env_lite_done
      env_lite_kept:
        DetailPrint "Keep existing .env.lite (holds per-install keys)"
      env_lite_done:
    !endif
    ; gojieba Chinese-segmentation dictionaries (runtime dependency, loaded
    ; from ./dict next to the exe; module cache is absent on end-user PCs).
    !if /FileExists "..\..\bin\dict\jieba.dict.utf8"
        SetOutPath "$INSTDIR\dict"
        File /r "..\..\bin\dict\*"
        SetOutPath $INSTDIR
    !endif

    ; --- Local patch: bundled docreader runtime -----------------------------
    ; Document parsing runs in a Python gRPC service. On a clean machine the
    ; backend cannot parse anything without the interpreter and dependencies
    ; (DOCREADER_PARSE_FAILED). dist\docreader-app is assembled by
    ; build-desktop.ps1: docreader source + a self-contained python runtime
    ; (base interpreter merged with site-packages, no pyvenv.cfg needed).
    ; cmd/desktop starts it automatically when nothing listens on 50051.
    !if /FileExists "..\..\..\..\..\dist\docreader-app\main.py"
        SetOutPath "$INSTDIR\docreader"
        File /r "..\..\..\..\..\dist\docreader-app\*"
        SetOutPath $INSTDIR
    !endif
    ; -----------------------------------------------------------------------

    ; Paths are relative to cmd/desktop/build/windows/installer.
    File "..\..\..\..\..\LICENSE"
    File "..\..\..\..\..\THIRD_PARTY_NOTICES.md"
    SetOutPath "$INSTDIR\licenses"
    File /r "..\..\..\..\..\licenses\*"
    SetOutPath $INSTDIR

    CreateShortCut "$SMPROGRAMS\${INFO_PRODUCTNAME}.lnk" "$INSTDIR\${PRODUCT_EXECUTABLE}"
    CreateShortCut "$DESKTOP\${INFO_PRODUCTNAME}.lnk" "$INSTDIR\${PRODUCT_EXECUTABLE}"

    ; --- Local patch: writable data dir ------------------------------------
    ; Desktop backend keeps its SQLite DB and uploaded files under ./data
    ; relative to the executable. Installed under Program Files, standard
    ; users cannot write there, which made the app silently fail to open on
    ; fresh machines. Create ./data and grant the built-in Users group
    ; recursive write access (installer already runs elevated).
    ; *S-1-5-32-545 is the Users group SID.
    CreateDirectory "$INSTDIR\data"
    ExecWait 'icacls "$INSTDIR" /grant *S-1-5-32-545:(OI)(CI)F /T /Q'
    ; -----------------------------------------------------------------------

    !insertmacro wails.associateFiles
    !insertmacro wails.associateCustomProtocols

    !insertmacro wails.writeUninstaller
SectionEnd

Section "uninstall"
    !insertmacro wails.setShellContext

    RMDir /r "$AppData\${PRODUCT_EXECUTABLE}" # Remove the WebView2 DataPath

    RMDir /r $INSTDIR

    Delete "$SMPROGRAMS\${INFO_PRODUCTNAME}.lnk"
    Delete "$DESKTOP\${INFO_PRODUCTNAME}.lnk"

    !insertmacro wails.unassociateFiles
    !insertmacro wails.unassociateCustomProtocols

    !insertmacro wails.deleteUninstaller
SectionEnd
