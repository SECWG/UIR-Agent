import { execFileSync } from "node:child_process";
import { resolve } from "node:path";
import { readPreparedRelease, releaseDirectory, root } from "./release.mjs";

const repository = "SECWG/UIR-Agent";
const tag = process.env.GITHUB_REF_NAME;
const releases = `repos/${repository}/releases`;

function gh(...args) {
  return execFileSync("gh", ["api", "--hostname", "github.com", ...args], {
    cwd: root,
    encoding: "utf8",
    stdio: ["ignore", "pipe", "inherit"],
    maxBuffer: 4 * 1024 * 1024,
    windowsHide: true,
  });
}

async function github(path, allowMissing = false) {
  const response = await fetch(
    `https://api.github.com/repos/${repository}/${path}`,
    {
      headers: {
        accept: "application/vnd.github+json",
        authorization: `Bearer ${process.env.GH_TOKEN}`,
        "x-github-api-version": "2022-11-28",
      },
      signal: AbortSignal.timeout(30000),
    },
  );
  if (allowMissing && response.status === 404) return null;
  if (!response.ok)
    throw new Error(`GitHub GET ${path} failed: HTTP ${response.status}`);
  return response.json();
}

async function checkTag(commit) {
  const ref = await github(`git/ref/tags/${tag}`);
  if (ref.ref !== `refs/tags/${tag}` || !ref.object?.sha)
    throw new Error(`Missing release tag ${tag}`);
  // 附注标签指向标签对象，需解析到提交后再与构建源码比较。
  const target =
    ref.object.type === "tag" ? await github(`commits/${tag}`) : ref.object;
  if (target.sha !== commit)
    throw new Error(`Remote tag ${tag} no longer matches the build commit`);
}

function findReleaseId() {
  // 尚未发布的草稿可能无法通过 REST 按标签查到。首次定位后固定使用同一个 ID。
  const result = JSON.parse(
    gh(
      "graphql",
      "-f",
      "query=query($owner:String!,$name:String!,$tag:String!){repository(owner:$owner,name:$name){release(tagName:$tag){databaseId}}}",
      "-f",
      "owner=SECWG",
      "-f",
      "name=UIR-Agent",
      "-f",
      `tag=${tag}`,
    ),
  );
  if (result.errors?.length || !result.data?.repository)
    throw new Error("GitHub release lookup failed");
  const match = result.data.repository.release;
  if (match === null) return null;
  if (!Number.isSafeInteger(match?.databaseId) || match.databaseId <= 0)
    throw new Error("Invalid release ID");
  return match.databaseId;
}

function checkRelease(release, id, draft) {
  if (
    !Number.isSafeInteger(id) ||
    id <= 0 ||
    release?.id !== id ||
    release.tag_name !== tag ||
    release.prerelease !== false ||
    release.draft !== draft
  )
    throw new Error(`Unexpected release identity or state for ${tag}`);
}

async function readDraft(id, justCreated = false) {
  // 新建后 REST 查询可能短暂返回 404。已存在的草稿消失时终止，避免误写重建的版本。
  const path = `releases/${id}`;
  let release = await github(path, justCreated);
  if (justCreated) {
    for (const delay of [1000, 2000, 4000]) {
      if (release) break;
      await new Promise((resolve) => setTimeout(resolve, delay));
      release = await github(path, true);
    }
  }
  checkRelease(release, id, true);
  return release;
}

function matchesAsset(actual, expected) {
  return (
    actual?.state === "uploaded" &&
    actual.size === expected.size &&
    actual.digest === `sha256:${expected.sha256}`
  );
}

function checkAssets(release, assets) {
  if (!Array.isArray(release.assets) || release.assets.length !== assets.length)
    throw new Error(`Expected ${assets.length} release attachments`);
  for (const expected of assets) {
    const matching = release.assets.filter(
      (item) => item.name === expected.name,
    );
    if (matching.length !== 1 || !matchesAsset(matching[0], expected))
      throw new Error(`Uploaded asset mismatch: ${expected.name}`);
  }
}

function checkPublished(release, id, prepared) {
  checkRelease(release, id, false);
  if (
    !release.published_at ||
    release.name !== `UIR-Agent ${prepared.version}` ||
    (release.body ?? "") !== ""
  )
    throw new Error(`Unexpected published metadata for ${tag}`);
  checkAssets(release, prepared.assets);
}

function deleteAsset(asset) {
  if (!Number.isSafeInteger(asset.id) || asset.id <= 0)
    throw new Error(`Invalid asset ID: ${asset.name}`);
  gh("--method", "DELETE", `${releases}/assets/${asset.id}`);
}

async function uploadPrograms(draft, assets) {
  const { id } = draft;
  // 仅清理早期草稿中由构建脚本生成的两个附件，遇到其他未知文件则保留现场。
  const obsolete = ["latest.json", "THIRD_PARTY_NOTICES.txt"];
  const allowed = new Set([...assets.map((item) => item.name), ...obsolete]);
  if (draft.assets.some((item) => !allowed.has(item.name)))
    throw new Error("Draft contains unexpected attachments");
  for (const item of draft.assets) {
    if (obsolete.includes(item.name)) {
      await readDraft(id);
      deleteAsset(item);
    }
  }
  for (const asset of assets) {
    const current = await readDraft(id);
    const existing = current.assets.find((item) => item.name === asset.name);
    if (matchesAsset(existing, asset)) continue;
    if (existing) {
      deleteAsset(existing);
      await readDraft(id);
    }
    gh(
      "--method",
      "POST",
      "--header",
      "Content-Type: application/octet-stream",
      "--header",
      `Content-Length: ${asset.size}`,
      "--input",
      resolve(releaseDirectory, asset.name),
      `https://uploads.github.com/${releases}/${id}/assets?name=${encodeURIComponent(asset.name)}`,
    );
  }
}

async function publish() {
  if (
    process.env.GITHUB_ACTIONS !== "true" ||
    process.env.GITHUB_REPOSITORY?.toLowerCase() !== repository.toLowerCase() ||
    process.env.GITHUB_EVENT_NAME !== "push" ||
    process.env.GITHUB_REF !== `refs/tags/${tag}` ||
    !process.env.GH_TOKEN
  )
    throw new Error("Publishing requires an official version tag push");

  const prepared = await readPreparedRelease(tag);
  const commit = execFileSync("git", ["rev-parse", "HEAD"], {
    cwd: root,
    encoding: "utf8",
    windowsHide: true,
  }).trim();
  await checkTag(commit);
  const metadata = [
    "-f",
    `name=UIR-Agent ${prepared.version}`,
    "-f",
    "body=",
    "-F",
    "prerelease=false",
  ];
  const existingId = findReleaseId();
  let draft;
  if (existingId === null) {
    const created = JSON.parse(
      gh(
        "--method",
        "POST",
        releases,
        "-f",
        `tag_name=${tag}`,
        "-f",
        `target_commitish=${commit}`,
        "-F",
        "draft=true",
        "-F",
        "generate_release_notes=false",
        ...metadata,
      ),
    );
    checkRelease(created, created.id, true);
    draft = await readDraft(created.id, true);
  } else {
    const existing = await github(`releases/${existingId}`);
    // 发布请求可能已成功但响应丢失。重跑只核验正式版，绝不覆盖已发布的文件。
    if (existing.draft === false) {
      checkPublished(existing, existingId, prepared);
      console.log(`Already published and verified ${tag}`);
      return;
    }
    checkRelease(existing, existingId, true);
    draft = existing;
  }

  const { id } = draft;
  if (
    /^[a-f0-9]{40}$/.test(draft.target_commitish) &&
    draft.target_commitish !== commit
  )
    throw new Error(`Draft for ${tag} belongs to a different commit`);
  await uploadPrograms(draft, prepared.assets);
  // 仅在远端标签不变且九个程序全部校验通过后公开，避免平台提前读到不完整的版本。
  await checkTag(commit);
  checkAssets(await readDraft(id), prepared.assets);
  const published = JSON.parse(
    gh(
      "--method",
      "PATCH",
      `${releases}/${id}`,
      "-F",
      "draft=false",
      ...metadata,
    ),
  );
  checkPublished(published, id, prepared);
  console.log(
    `Published ${tag} with ${prepared.assets.length} verified programs`,
  );
}

try {
  await publish();
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
}
