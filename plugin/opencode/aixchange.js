// aixchange для opencode: перед сообщением человека кладёт в контекст сессии новые письма (axc hook opencode).
// Нового нет — ничего не добавляется. Ставит и обновляет `axc setup opencode`.
import { execFile } from "node:child_process"

const BASH = "__BASH__"
const AXC = "__AXC__"

const letters = (cwd, start) =>
  new Promise((resolve) => {
    const args = [AXC, "hook", "opencode"]
    if (start) args.push("--start")
    const p = execFile(BASH, args, { cwd, timeout: 15000, windowsHide: true, maxBuffer: 1 << 20 }, (err, out) => resolve(err ? "" : String(out).trim()))
    p.stdin?.end()
  })

export default {
  id: "aixchange",
  async setup(ctx) {
    const started = new Set()
    await ctx.session.hook("prompt", async (event) => {
      const sessionID = event.sessionID
      const start = !started.has(sessionID)
      started.add(sessionID)
      try {
        const text = await letters(ctx.location.directory, start)
        if (text) await ctx.session.instructions.entry.put({ sessionID, key: "aixchange", value: text })
      } catch {} // почта не должна мешать работе
    })
  },
}
