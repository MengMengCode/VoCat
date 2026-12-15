import type { IncomingCallAction } from "../types";

export const incomingCallActionLabels: Record<IncomingCallAction, string> = {
  ignore: "仅记录来电",
  reject: "自动拒接",
  record: "自动接听并录音",
};
