import { afterAll, describe, expect, it, mock } from "bun:test";
import * as routing from "@tanstack/react-router";
import type { AnyRouter } from "@tanstack/react-router";
import type { ReactElement } from "react";
import * as client from "react-dom/client";

// The app is started as the page starts it, on a root that keeps what it is asked to draw.
const realClient = { ...client };
const realRouting = { ...routing };
const realDocument = Reflect.get(globalThis, "document");
let app: ReactElement<{ children: ReactElement<{ router: AnyRouter }> }> | undefined;
mock.module("react-dom/client", () => ({
  ...realClient,
  createRoot: () => ({
    render: (tree: typeof app) => {
      app = tree;
    },
  }),
}));
// There is no browser history to read, so the router is made as a server makes one.
mock.module("@tanstack/react-router", () => ({
  ...realRouting,
  createRouter: (options: object) =>
    Reflect.apply(realRouting.createRouter, undefined, [{ ...options, isServer: true }]),
}));
Reflect.set(globalThis, "document", { getElementById: () => ({}) });
try {
  await import("./main");
} finally {
  Reflect.set(globalThis, "document", realDocument);
}
afterAll(() => {
  mock.module("react-dom/client", () => realClient);
  mock.module("@tanstack/react-router", () => realRouting);
});

describe("the app's routes", () => {
  it.each(["/", "/stats", "/config", "/autonomy"])(
    "keep only a named project from the address of %s",
    (path) => {
      const router = app?.props.children.props.router;
      const searchOf = (search: object) => router?.matchRoutes(path, search).at(-1)?.search;
      expect(searchOf({ project: "acme/widgets" })).toEqual({ project: "acme/widgets" });
      expect(searchOf({ project: 7 })).not.toHaveProperty("project", 7);
    },
  );
});
