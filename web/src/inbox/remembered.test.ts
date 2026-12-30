import { afterEach, beforeEach, describe, expect, it } from "bun:test";
import { readRemembered, writeRemembered } from "./merge-state";

type Entry = { expiresAt: number; value: string };

function isEntry(value: unknown): value is Entry {
  if (typeof value !== "object" || value === null) {
    return false;
  }
  const entry = value as Record<string, unknown>;
  return typeof entry.expiresAt === "number" && typeof entry.value === "string";
}

function fakeStorage() {
  const values = new Map<string, string>();
  return {
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => {
      values.set(key, value);
    },
    removeItem: (key: string) => {
      values.delete(key);
    },
    clear: () => {
      values.clear();
    },
    key: (index: number) => [...values.keys()][index] ?? null,
    get length() {
      return values.size;
    },
  };
}

let storage: ReturnType<typeof fakeStorage>;
const originalSession = Object.getOwnPropertyDescriptor(globalThis, "sessionStorage");
const originalLocal = Object.getOwnPropertyDescriptor(globalThis, "localStorage");
const originalWindow = Object.getOwnPropertyDescriptor(globalThis, "window");

function restoreSession() {
  if (originalSession === undefined) {
    Reflect.deleteProperty(globalThis, "sessionStorage");
  } else {
    Object.defineProperty(globalThis, "sessionStorage", originalSession);
  }
  if (originalLocal === undefined) {
    Reflect.deleteProperty(globalThis, "localStorage");
  } else {
    Object.defineProperty(globalThis, "localStorage", originalLocal);
  }
  if (originalWindow === undefined) {
    Reflect.deleteProperty(globalThis, "window");
  } else {
    Object.defineProperty(globalThis, "window", originalWindow);
  }
}

describe("remembered storage", () => {
  beforeEach(() => {
    storage = fakeStorage();
    Reflect.set(globalThis, "sessionStorage", storage);
  });

  afterEach(() => {
    restoreSession();
  });

  it("returns nothing for corrupt, non-object or unreadable stored data", () => {
    const key = "test.remembered.corrupt";
    storage.setItem(key, "{not json");
    expect(readRemembered(key, Date.now(), isEntry)).toEqual({});
    for (const raw of ["null", "[]", '"text"', "3"]) {
      storage.setItem(key, raw);
      expect(readRemembered(key, Date.now(), isEntry)).toEqual({});
    }
    Reflect.set(globalThis, "sessionStorage", {
      ...storage,
      getItem: () => {
        throw new Error("denied");
      },
    });
    expect(readRemembered(key, Date.now(), isEntry)).toEqual({});
  });

  it("filters entries by the validator and by expiresAt", () => {
    const key = "test.remembered.filter";
    const now = Date.now();
    storage.setItem(
      key,
      JSON.stringify({
        good: { expiresAt: now + 1_000, value: "ok" },
        old: { expiresAt: now, value: "old" },
        bad: { expiresAt: "soon", value: "bad" },
        other: { expiresAt: now + 1_000 },
      }),
    );
    expect(readRemembered(key, now, isEntry)).toEqual({
      good: { expiresAt: now + 1_000, value: "ok" },
    });
  });

  it("writes entries, removes the key when empty and swallows a refusing store", () => {
    const key = "test.remembered.write";
    const now = Date.now();
    writeRemembered(key, { one: { expiresAt: now + 1_000, value: "1" } });
    expect(JSON.parse(storage.getItem(key) ?? "null")).toEqual({
      one: { expiresAt: now + 1_000, value: "1" },
    });
    writeRemembered(key, {});
    expect(storage.getItem(key)).toBeNull();

    Reflect.set(globalThis, "sessionStorage", {
      ...storage,
      setItem: () => {
        throw new Error("denied");
      },
      removeItem: () => {
        throw new Error("denied");
      },
    });
    expect(() =>
      writeRemembered(key, { one: { expiresAt: now + 1_000, value: "1" } }),
    ).not.toThrow();
  });

  it("falls back to memory when sessionStorage throws, never to localStorage", () => {
    const key = "test.remembered.fallback";
    const now = Date.now();
    const local = fakeStorage();
    Reflect.set(globalThis, "localStorage", local);
    Object.defineProperty(globalThis, "sessionStorage", {
      configurable: true,
      get() {
        throw new Error("denied");
      },
    });
    writeRemembered(key, { one: { expiresAt: now + 1_000, value: "1" } });
    expect(readRemembered(key, now, isEntry)).toEqual({
      one: { expiresAt: now + 1_000, value: "1" },
    });
    expect(local.length).toBe(0);
  });

  it("uses window.sessionStorage when no global sessionStorage exists", () => {
    const key = "test.remembered.window";
    const now = Date.now();
    const windowStore = fakeStorage();
    Reflect.deleteProperty(globalThis, "sessionStorage");
    Reflect.set(globalThis, "window", { sessionStorage: windowStore });
    writeRemembered(key, { one: { expiresAt: now + 1_000, value: "1" } });
    expect(windowStore.length).toBe(1);
    expect(readRemembered(key, now, isEntry)).toEqual({
      one: { expiresAt: now + 1_000, value: "1" },
    });
  });
});
