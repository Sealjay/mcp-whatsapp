# Build on Windows

Build directly with Go on Windows. You do not need Make or Bash. The SQLite driver needs CGO and a C compiler.

1. Install [MSYS2](https://www.msys2.org/). In its UCRT64 terminal, install GCC:

   ```sh
   pacman -S --needed mingw-w64-ucrt-x86_64-gcc
   ```

2. Add the MSYS2 `ucrt64\bin` directory (usually `C:\msys64\ucrt64\bin`) to `PATH`. The [MinGW setup guide](https://code.visualstudio.com/docs/cpp/config-mingw) has more detail.

3. From the repository root in PowerShell, enable CGO and build the executable:

   ```powershell
   go env -w CGO_ENABLED=1
   New-Item -ItemType Directory -Force bin
   go build -o .\bin\whatsapp-mcp.exe .\cmd\whatsapp-mcp
   ```

If the build cannot find GCC, check `gcc --version` in the same PowerShell session. If the binary reports that `go-sqlite3` requires cgo, check `go env CGO_ENABLED` and rebuild.
