import { describe, expect, it } from "bun:test";
import { linesFigures, modelName, wholePercent } from "./format";
import type { Tile } from "./types";

describe("wholePercent", () => {
  it("rounds a tie to the even percent, as the endpoint's strings do", () => {
    expect(wholePercent(0.625)).toBe("62%");
    expect(wholePercent(0.375)).toBe("38%");
    expect(wholePercent(0.005)).toBe("0%");
    expect(wholePercent(0.035)).toBe("4%");
  });

  it("rounds a share past the tie up", () => {
    expect(wholePercent(0.6250001)).toBe("63%");
    expect(wholePercent(0.626)).toBe("63%");
  });

  it("prints an ordinary share as its whole percentage", () => {
    expect(wholePercent(0.62)).toBe("62%");
    expect(wholePercent(1)).toBe("100%");
  });
});

describe("modelName", () => {
  it("names a model once whatever provider ran it", () => {
    expect(modelName("opencode-go/deepseek-v4.1-flash")).toBe("DeepSeek V4.1 Flash");
    expect(modelName("command-code/deepseek/deepseek-v4.1-flash")).toBe("DeepSeek V4.1 Flash");
    expect(modelName("deepseek-v4.1-flash")).toBe("DeepSeek V4.1 Flash");
  });

  it("leaves the contributor suffix out of a model's name", () => {
    expect(modelName("opencode-go/muse-spark-1.3-contributor")).toBe("Muse Spark 1.3");
    expect(modelName("command-code/meta/muse-spark-1.3-contributor")).toBe("Muse Spark 1.3");
  });

  it.each([
    ["opencode-go/claude-haiku-5-5", "Claude Haiku 5.5"],
    ["opencode-go/deepseek-v4-pro", "DeepSeek V4 Pro"],
    ["opencode-go/deepseek-v4.1-flash-fast", "DeepSeek V4.1 Flash Fast"],
    ["opencode-go/glm-5.3-flash", "GLM 5.3 Flash"],
    ["opencode-go/glm-5.4", "GLM 5.4"],
    ["gemini/gemini-3.5-flash-lite", "Gemini 3.5 Flash Lite"],
    ["opencode-go/gpt-6-luna", "GPT 6 Luna"],
    ["opencode-go/longcat-2.5", "LongCat 2.5"],
    ["opencode-go/mimo-v2.6-pro", "MiMo V2.6 Pro"],
    ["opencode-go/minimax-m4", "MiniMax M4"],
    ["opencode-go/qwen3.8-max", "Qwen3.8 Max"],
    ["vendor/new-model", "New Model"],
  ])("builds the name of %s from its id", (id, name) => {
    expect(modelName(id)).toBe(name);
  });

  it("joins only the parts of a version, not a date or a size after it", () => {
    expect(modelName("claude-haiku-5-5-20251001")).toBe("Claude Haiku 5.5 20251001");
    expect(modelName("glm-4-32b")).toBe("GLM 4 32b");
  });

  it("reads a word that is an Object property as a word", () => {
    expect(modelName("constructor-1")).toBe("Constructor 1");
  });
});

describe("linesFigures", () => {
  const tile: Tile = {
    prs: [175],
    asked: 10,
    agent_lines: 7982,
    owner_lines: 3440,
    rate: "43.1%",
    rate_value: 0.431,
    previous_rate_value: null,
    trend: "flat",
  };

  it("states the owner lines of the agent lines, with thousands separators", () => {
    expect(linesFigures(tile)).toBe("3,440 of 7,982");
  });

  it("states nothing for a window with no agent lines", () => {
    expect(linesFigures({ ...tile, agent_lines: 0, owner_lines: 4715 })).toBeNull();
  });
});
