import { useQuery } from "@tanstack/react-query";
import { clientForSessionHost } from "../lib/host-clients";
import { LOCAL_HOST } from "../lib/hosts";

export function terminalModelParametersQueryKey(sessionId: string, generation: string, hostId?: string) {
	return ["terminal-model-parameters", hostId ?? LOCAL_HOST, sessionId, generation] as const;
}

export function useTerminalModelParameters(sessionId: string, generation: string, enabled: boolean, hostId?: string) {
	return useQuery({
		queryKey: terminalModelParametersQueryKey(sessionId, generation, hostId),
		enabled,
		staleTime: 0,
		refetchOnMount: "always",
		refetchOnWindowFocus: false,
		refetchOnReconnect: false,
		refetchInterval: false,
		retry: false,
		// Deliberately share an in-flight request across quick re-entry. The
		// daemon bounds the read; a late response stays scoped to its generation.
		queryFn: async () => {
			const { data, error } = await clientForSessionHost(hostId).GET("/api/v1/sessions/{sessionId}/terminal-model-parameters", {
				params: { path: { sessionId } },
			});
			if (error || !data) throw new Error("Saved model parameters could not be confirmed");
			return data;
		},
	});
}
