import { execFileSync } from "node:child_process";
import { fileURLToPath } from "node:url";

const root = fileURLToPath(new URL("../", import.meta.url));
const mode = process.argv[2];
if (process.argv.length !== 3 || !["--check", "--write"].includes(mode)) {
  console.error("Usage: node scripts/format.mjs --check|--write");
  process.exit(1);
}

try {
  // 用项目选定的 Go 工具链运行固定版本的 goimports。
  const toolchain = execFileSync("go", ["env", "GOVERSION"], {
    cwd: root,
    encoding: "utf8",
    windowsHide: true,
  }).trim();
  const output = execFileSync(
    "go",
    [
      "run",
      "golang.org/x/tools/cmd/goimports@v0.52.0",
      mode === "--write" ? "-w" : "-l",
      "-local",
      "github.com/SECWG/UIR-Agent",
      "cmd",
      "internal",
    ],
    {
      cwd: root,
      env: { ...process.env, GOTOOLCHAIN: toolchain },
      encoding: "utf8",
      stdio: ["ignore", "pipe", "inherit"],
      windowsHide: true,
    },
  );
  if (output.trim()) {
    console.error(output.trim());
    console.error("Run node scripts/format.mjs --write to format these files.");
    process.exitCode = 1;
  }
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
}
