// Asks before a tool runs. Loaded by providers/pi of
// github.com/i-am-hero-dev/agents, which answers the dialog with a JSON
// decision. It fails closed: anything but {"allow": true} blocks the tool.
const unasked = new Set<string>(/*UNASKED*/ []);

export default function (pi: any) {
  pi.on("tool_call", async (event: any, ctx: any) => {
    if (unasked.has(event.toolName)) return;
    const answer = await ctx.ui.input(
      "agents-approval:" + event.toolCallId,
      JSON.stringify({ tool: event.toolName, input: event.input }),
    );
    const decision = answer === undefined ? {} : JSON.parse(answer);
    if (decision.allow !== true) {
      return { block: true, reason: decision.message || "denied by the user" };
    }
    if (decision.input) {
      for (const key of Object.keys(event.input)) delete event.input[key];
      Object.assign(event.input, decision.input);
    }
  });
}
