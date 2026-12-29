import { describe, expect, it } from "vitest";
import { newPasswordProblem, secretValueProblem, setupCodeProblem } from "./rules";

describe("setupCodeProblem", () => {
  it("accepts eight characters, in either case", () => {
    expect(setupCodeProblem("ABCD2345")).toBeNull();
    expect(setupCodeProblem("abcd2345")).toBeNull();
  });

  it("refuses any other length", () => {
    expect(setupCodeProblem("ABCD234")).toBe("The setup code is 8 characters; this is 7.");
    expect(setupCodeProblem("ABCD23456")).toBe("The setup code is 8 characters; this is 9.");
  });
});

describe("newPasswordProblem", () => {
  it("accepts 8 characters typed the same twice", () => {
    expect(newPasswordProblem("12345678", "12345678")).toBeNull();
  });

  it("counts characters, not UTF-16 units", () => {
    expect(newPasswordProblem("😀".repeat(8), "😀".repeat(8))).toBeNull();
    expect(newPasswordProblem("😀".repeat(4), "😀".repeat(4))).toBe(
      "A password needs at least 8 characters; this has 4.",
    );
  });

  it("refuses more than 1024 bytes of UTF-8", () => {
    expect(newPasswordProblem("a".repeat(1024), "a".repeat(1024))).toBeNull();
    expect(newPasswordProblem("é".repeat(513), "é".repeat(513))).toBe(
      "A password can be at most 1024 bytes; this is 1026.",
    );
  });

  it("refuses two different entries", () => {
    expect(newPasswordProblem("12345678", "12345679")).toBe("The two passwords differ.");
  });
});

describe("secretValueProblem", () => {
  it("accepts 1 byte to 64 KiB, and nothing else", () => {
    expect([secretValueProblem(1), secretValueProblem(65536)]).toEqual([null, null]);
    expect(secretValueProblem(0)).toBe("The value is empty.");
    expect(secretValueProblem(65537)).toBe("The value is over 64 KiB.");
  });
});
