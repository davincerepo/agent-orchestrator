// Use the build machine's local clock and 24-hour time, once per package.
export function fleetBuildNumber(shortCommit, now = new Date()) {
	if (!/^[a-f0-9]{7,40}$/i.test(shortCommit)) throw new Error("A short Git HEAD commit is required for the Fleet build number");
	if (!Number.isFinite(now.getTime())) throw new Error("A valid Fleet build timestamp is required");
	const timestamp = [
		now.getFullYear() % 100,
		now.getMonth() + 1,
		now.getDate(),
		now.getHours(),
		now.getMinutes(),
		now.getSeconds(),
	].map((value) => String(value).padStart(2, "0")).join("");
	return `${shortCommit}-${timestamp}`;
}
