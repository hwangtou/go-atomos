// Executed by TestManagedBrowser with loopback-only test credentials.
const { chromium } = require("playwright");
const { execFileSync, spawn } = require("node:child_process");
const { once } = require("node:events");
const assert = require("node:assert/strict");
const [bin, west, east, north, element] = process.argv.slice(2);
const list = [west, east, north].join(",");
const env = { ...process.env, ATOMOS_DEBUG_TOKEN: "reader",
  ATOMOS_ADMIN_TOKEN: "local-integration-administrator",
  ATOMOS_EDITOR_TOKEN: "local-integration-editor-token" };
const cli = (...args) => JSON.parse(execFileSync(bin, args, {env, encoding:"utf8"}));

async function check() {
  const browser = await chromium.launch({
    executablePath: process.env.CHROMIUM_PATH || "/usr/bin/chromium", headless: true
  });
  const errors = [];
  async function open(credentials) {
    const proc = spawn(bin, ["ui",list], {env:credentials});
    consoles.push(proc);
    const [line] = await once(proc.stdout,"data");
    const page = await browser.newPage({viewport:{width:1300,height:780}});
    page.on("pageerror", e => errors.push(e.message));
    page.setDefaultTimeout(22000);
    await page.goto(line.toString().trim().split(" ").at(-1));
    await page.locator('[data-tab="Shards"]').click();
    await page.getByRole("button",{name:"Plan",exact:true}).click();
    await page.selectOption("#destination",{label:"east"});
    const response = page.waitForResponse(r=>r.url().includes("/shard?"));
    await page.click("#previewMove");
    assert.deepEqual(await (await response).json(),cli("preview",list,"east","0","preview"));
    await page.locator("#planActors").getByText("ledger",{exact:false}).waitFor();
    return page;
  }
  const consoles = [];
  try {
    const viewer = await open({...env,ATOMOS_ADMIN_TOKEN:"",ATOMOS_EDITOR_TOKEN:""});
    assert.equal(await viewer.locator("#approveMove").isVisible(),false);
    await viewer.close();
    const page = await open(env);
    await page.click("#approveMove");
    await page.locator("#planSummary").getByText(/Follow progress/).waitFor();
    await page.click("#dismissMove");
    await page.locator("#items").getByText("ready",{exact:true}).waitFor();
    const result = cli("cluster",list);
    assert.equal(result.length,3);
    for (const node of result) {
      assert.equal(node.Runtime.Shards[0].Owner,"east");
      assert.equal(node.Runtime.Shards[0].Phase,"ready");
    }
    assert.equal(cli("inspect",east,element,"ledger").Data,"saved-ledger");
    await page.locator('[data-tab="Directory"]').click();
    assert.equal(await page.locator("#items tr").count(),2);
    await page.locator('[data-tab="Changes"]').click();
    await page.locator("#items").getByText("transferred",{exact:true}).waitFor();
    await page.setViewportSize({width:390,height:840});
    await page.locator('[data-tab="Shards"]').click();
    await page.locator("#items").getByText("east",{exact:true}).first().waitFor();
    assert.deepEqual(errors,[]);
    console.log("PASS three nodes, CLI/GUI preview parity, viewer restrictions, approved move, checkpoint, audit and narrow viewport");
  } finally {
    for (const child of consoles) child.kill("SIGTERM");
    await browser.close();
  }
}
check().catch(e=>{console.error(e.message.replace(/#[a-f0-9]{64}/g,"#..."));process.exitCode=1});
