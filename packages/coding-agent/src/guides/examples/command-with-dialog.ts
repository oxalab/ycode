// A slash command (/pick-color red green blue) that asks the user to choose.
// Command handlers may be async: nothing uses their return value.
export default function (pi: any) {
  pi.registerCommand("pick-color", {
    description: "Pick a color from a list",
    handler: async (args: string, ctx: any) => {
      const words = args.split(" ").filter((w) => w !== "");
      const options = words.length > 0 ? words : ["red", "green", "blue"];

      // select resolves with the INDEX of the choice, or -1 if cancelled.
      const index = await ctx.ui.select("Pick a color", options);
      if (index < 0) {
        ctx.ui.notify("Cancelled", "warning");
        return;
      }
      ctx.ui.notify("You picked " + options[index]);
    },
  });
}
