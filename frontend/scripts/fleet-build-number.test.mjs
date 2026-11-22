// @vitest-environment node
import { expect, it } from "vitest";
import { fleetBuildNumber } from "./fleet-build-number.mjs";

it("keeps Git's short HEAD and formats local time with seconds and 24-hour hours", () => {
	expect(fleetBuildNumber("abc123def", new Date(2026, 0, 2, 23, 4, 5))).toBe("abc123def-260102230405");
	expect(fleetBuildNumber("abc123d", new Date(2027, 0, 1, 0, 0, 0))).toBe("abc123d-270101000000");
});

it("refuses missing commit metadata or an invalid clock", () => {
	expect(() => fleetBuildNumber("unknown")).toThrow("Git HEAD");
	expect(() => fleetBuildNumber("abc123d", new Date("invalid"))).toThrow("timestamp");
});
