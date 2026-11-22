import { expect, it } from "vitest";
import { fleetBuildDefines } from "./build";

it("bakes the captured build number into Fleet", () => {
	expect(fleetBuildDefines({ AO_DESKTOP_FLAVOR: "fleet-portable", AO_FLEET_BUILD_NUMBER: "abc123def-261122230405" })).toEqual({
		__AO_FLEET_PORTABLE__: "true",
		__AO_FLEET_BUILD_NUMBER__: '"abc123def-261122230405"',
	});
});

it("keeps Fleet build metadata out of upstream builds", () => {
	expect(fleetBuildDefines({ AO_FLEET_BUILD_NUMBER: "abc123def-261122230405" })).toEqual({
		__AO_FLEET_PORTABLE__: "false",
		__AO_FLEET_BUILD_NUMBER__: '""',
	});
});
