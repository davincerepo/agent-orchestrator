import profile from "./profile.json";

export function fleetBuildDefines(env: Record<string, string | undefined> = process.env) {
	const enabled = env.AO_DESKTOP_FLAVOR === profile.flavor;
	return {
		__AO_FLEET_PORTABLE__: JSON.stringify(enabled),
		__AO_FLEET_BUILD_NUMBER__: JSON.stringify(enabled ? env.AO_FLEET_BUILD_NUMBER || "" : ""),
	};
}
