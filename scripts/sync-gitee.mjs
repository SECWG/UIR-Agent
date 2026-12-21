import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { resolve } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import {
  maxFileSize,
  maxTotalSize,
  programNames,
  root,
  stableVersion,
} from "./release.mjs";

const repository = "SECWG/UIR-Agent";
const remote = `https://gitee.com/${repository}.git`;
const main = "refs/heads/main";

class TemporaryError extends Error {}

async function retry(operation, sleep) {
  for (let attempt = 0; ; attempt++) {
    try {
      return await operation();
    } catch (error) {
      if (!(error instanceof TemporaryError) || attempt === 2) throw error;
      console.warn(`${error.message}. Retrying (${attempt + 1}/2)`);
      await sleep(2000 * 2 ** attempt);
    }
  }
}

function api(base, token, request) {
  return async (
    path,
    { method = "GET", body, missing = false, asset } = {},
  ) => {
    const headers = { authorization: `Bearer ${token}` };
    if (asset) headers.accept = "application/octet-stream";
    if (body && !(body instanceof FormData)) {
      headers["content-type"] = "application/json";
      body = JSON.stringify(body);
    }
    const label = `${new URL(base).hostname} ${method} ${path}`;
    const signal = AbortSignal.timeout(
      asset || body instanceof FormData ? 120000 : 30000,
    );
    try {
      let response = await request(base + path, {
        method,
        headers,
        body,
        redirect: "manual",
        signal,
      });
      // GitHub 与 Gitee 会重定向到对象存储。签名地址不携带原站的令牌。
      if (asset && [301, 302, 303, 307, 308].includes(response.status)) {
        const location = response.headers.get("location");
        if (!location?.startsWith("https://"))
          throw new Error(`Invalid redirect for ${asset.name}`);
        response = await request(location, { signal, redirect: "error" });
      }
      if (missing && response.status === 404) return null;
      if (!response.ok) {
        const temporary =
          [408, 409, 429].includes(response.status) ||
          response.status >= 500 ||
          (asset && response.status === 404);
        const Failure = temporary ? TemporaryError : Error;
        throw new Failure(`${label} failed (HTTP ${response.status})`);
      }
      if (asset) {
        const bytes = Buffer.alloc(asset.size);
        let offset = 0;
        for await (const chunk of response.body) {
          if (offset + chunk.length > asset.size)
            throw new Error(`Unexpected size: ${asset.name}`);
          bytes.set(chunk, offset);
          offset += chunk.length;
        }
        if (offset !== asset.size)
          throw new TemporaryError(`Incomplete download: ${asset.name}`);
        if (
          `sha256:${createHash("sha256").update(bytes).digest("hex")}` !==
          asset.digest
        ) {
          throw new Error(`SHA-256 mismatch: ${asset.name}`);
        }
        return bytes;
      }
      if (response.status === 204) return null;
      return await response.json();
    } catch (error) {
      // 错误信息不包含请求体、带签名的下载地址或凭据。
      if (
        signal.aborted ||
        error instanceof TypeError ||
        error instanceof SyntaxError
      ) {
        throw new TemporaryError(
          `${label} failed or returned an incomplete response`,
        );
      }
      throw error;
    }
  };
}

function validId(id) {
  return Number.isSafeInteger(id) && id > 0;
}

function checkSource(release, tag, commit) {
  if (
    release?.tag_name !== tag ||
    release.draft !== false ||
    release.prerelease !== false ||
    !release.published_at
  ) {
    throw new Error(`Expected a published, stable GitHub release for ${tag}`);
  }
  if (!/^[a-f0-9]{40}$/.test(commit) || !matchesCommit(release, commit))
    throw new Error(`Unexpected GitHub commit for ${tag}`);
  const { assets } = release;
  if (
    !Array.isArray(assets) ||
    assets.length !== programNames.length ||
    programNames.some((name) => !assets.some((asset) => asset?.name === name))
  ) {
    throw new Error("Expected the nine official Agent programs");
  }
  for (const asset of assets) {
    if (
      !validId(asset.id) ||
      asset.state !== "uploaded" ||
      !Number.isSafeInteger(asset.size) ||
      asset.size <= 0 ||
      asset.size > maxFileSize ||
      !/^sha256:[a-f0-9]{64}$/.test(asset.digest)
    ) {
      throw new Error(`Invalid GitHub asset: ${asset.name}`);
    }
  }
  if (assets.reduce((n, file) => n + file.size, 0) > maxTotalSize) {
    throw new Error("Release exceeds the total size limit");
  }
}

// target_commitish 也可以是分支名。只有明确给出提交时才直接比对，标签以 Git 为准。
function matchesCommit(release, commit) {
  return (
    !/^[0-9a-f]{40}$/.test(release.target_commitish) ||
    release.target_commitish === commit
  );
}

function checkTarget(release, tag, commit) {
  if (
    !validId(release?.id) ||
    release.tag_name !== tag ||
    !matchesCommit(release, commit)
  ) {
    throw new Error(`Unexpected Gitee release for ${tag}`);
  }
}

async function mirrorRelease(source, commit, download, gitee) {
  const tag = source.tag_name;
  const metadata = {
    tag_name: tag,
    name: source.name || tag,
    body: source.body || source.name || tag,
  };
  // 令牌权限或网络异常时不能把查询失败当作首次创建。空记录也可能是 HTTP 200 + null。
  let release = await gitee(`/releases/tags/${tag}`, { missing: true });
  if (release !== null) checkTarget(release, tag, commit);
  const existing = release
    ? await gitee(`/releases/${release.id}/attach_files?per_page=100`)
    : [];
  if (!Array.isArray(existing) || existing.length >= 100)
    throw new Error("Invalid or incomplete Gitee attachment list");

  const pending = [];
  for (const asset of source.assets) {
    const matches = existing.filter((file) => file.name === asset.name);
    if (!matches.length) {
      pending.push({ asset, bytes: await download(asset) });
      continue;
    }
    const [file] = matches;
    if (matches.length !== 1 || !validId(file.id) || file.size !== asset.size) {
      throw new Error(`Conflicting Gitee attachment: ${asset.name}`);
    }
    // Gitee 列表不含摘要，重跑时必须核对内容才能跳过同名附件。
    await gitee(`/releases/${release.id}/attach_files/${file.id}/download`, {
      asset,
    });
    console.log(`Verified existing ${asset.name}`);
  }

  // Gitee 没有草稿状态。新建时暂存为预览版，全部附件校验通过后再转为正式版。
  if (!release) {
    release = await gitee("/releases", {
      method: "POST",
      body: { ...metadata, target_commitish: commit, prerelease: true },
    });
    checkTarget(release, tag, commit);
  }

  const path = `/releases/${release.id}`;
  for (const { asset, bytes } of pending) {
    const body = new FormData();
    body.set("file", new Blob([bytes]), asset.name);
    const file = await gitee(`${path}/attach_files`, { method: "POST", body });
    if (
      !validId(file?.id) ||
      file.name !== asset.name ||
      file.size !== asset.size
    ) {
      throw new TemporaryError(`Unconfirmed Gitee upload: ${asset.name}`);
    }
    await gitee(`${path}/attach_files/${file.id}/download`, { asset });
    console.log(`Uploaded and verified ${asset.name}`);
  }

  // 两个站点可能使用不同的换行符，避免每次补同步都改写发行说明。
  const matchesMetadata = (item) =>
    item.prerelease === false &&
    item.name === metadata.name &&
    item.body?.replaceAll("\r\n", "\n") ===
      metadata.body.replaceAll("\r\n", "\n");
  if (!matchesMetadata(release)) {
    const updated = await gitee(path, {
      method: "PATCH",
      body: { ...metadata, prerelease: false },
    });
    checkTarget(updated, tag, commit);
    if (updated.id !== release.id || !matchesMetadata(updated))
      throw new Error(`Gitee did not confirm the published release for ${tag}`);
  }
  console.log(
    `Gitee ${tag}: ${source.assets.length} verified, ${pending.length} uploaded`,
  );
}

function pushRefs(exec, token, refs) {
  // 仅为本次 Git 调用配置认证头，令牌不进入命令行和仓库配置。
  const args = [
    "-c",
    "http.followRedirects=false",
    "push",
    "--no-follow-tags",
    remote,
    ...refs.map((ref) => `${ref}:${ref}`),
  ];
  try {
    exec("git", args, {
      cwd: root,
      timeout: 120000,
      stdio: "pipe",
      env: {
        ...process.env,
        GIT_TERMINAL_PROMPT: "0",
        GIT_CONFIG_COUNT: "1",
        GIT_CONFIG_KEY_0: "http.https://gitee.com/.extraheader",
        GIT_CONFIG_VALUE_0: `Authorization: Basic ${Buffer.from("SECWG:" + token).toString("base64")}`,
      },
    });
  } catch (error) {
    const reason = String(error.stderr);
    if (/rejected|non-fast-forward|already exists/i.test(reason))
      throw new Error(
        "Gitee rejected the ref update. Check for conflicts. No force push was attempted.",
      );
    if (/authentication failed|permission denied|403|401/i.test(reason))
      throw new Error("Check GITEE_TOKEN and repository write access");
    throw new TemporaryError("Git transfer to Gitee failed");
  }
  console.log(`Synced ${refs.join(", ")}`);
}

export async function syncGitee(
  env,
  { exec = execFileSync, request = fetch, sleep = delay } = {},
) {
  const { GITHUB_EVENT_NAME: event, GITHUB_REF: ref, GITEE_TOKEN: token } = env;
  if (
    env.GITHUB_ACTIONS !== "true" ||
    env.GITHUB_REPOSITORY !== repository ||
    !token
  ) {
    throw new Error(
      `Run in ${repository} Actions with the GITEE_TOKEN repository secret`,
    );
  }
  const push = (...refs) => retry(() => pushRefs(exec, token, refs), sleep);

  if (event === "push") {
    if (ref !== main && !ref?.startsWith("refs/tags/"))
      throw new Error("Unsupported source ref");
    exec("git", ["check-ref-format", ref], { cwd: root });
    return push(ref);
  }
  const tag = env.RELEASE_TAG || "";
  if (event === "workflow_dispatch" && ref === main) {
    if (!tag) return push(main, "refs/tags/*");
  } else if (event !== "release" || ref !== `refs/tags/${tag}`) {
    throw new Error("Unexpected release event or ref");
  }
  if (
    !tag.startsWith("v") ||
    !stableVersion.test(tag.slice(1)) ||
    !env.GH_TOKEN
  ) {
    throw new Error("A stable release tag (vX.Y.Z) and GH_TOKEN are required");
  }
  const tagRef = `refs/tags/${tag}`;
  const commit = exec("git", ["rev-parse", "--verify", `${tagRef}^{commit}`], {
    cwd: root,
    encoding: "utf8",
  }).trim();
  const github = api(
    `https://api.github.com/repos/${repository}`,
    env.GH_TOKEN,
    request,
  );
  const gitee = api(
    `https://gitee.com/api/v5/repos/${repository}`,
    token,
    request,
  );
  const source = await retry(() => github(`/releases/tags/${tag}`), sleep);
  checkSource(source, tag, commit);
  await push(tagRef);
  // 只在本次运行内复用已校验的 GitHub 附件，Gitee 端每次都重新核对。
  const cache = new Map();
  async function download(asset) {
    if (!cache.has(asset.name)) {
      const bytes = await github(`/releases/assets/${asset.id}`, { asset });
      cache.set(asset.name, bytes);
    }
    return cache.get(asset.name);
  }
  // POST 的响应可能丢失。重试先查同一标签和已有附件，避免重复创建或上传。
  await retry(() => mirrorRelease(source, commit, download, gitee), sleep);
}

if (
  process.argv[1] &&
  resolve(process.argv[1]) === fileURLToPath(import.meta.url)
) {
  try {
    await syncGitee(process.env);
  } catch (error) {
    console.error(error.message);
    process.exitCode = 1;
  }
}
