import { useCallback, useRef } from "react";
import { claimMobilePairing, type MobilePairingClaim } from "./mobile-pairing-request";

type Request = <T>(path: string, init: RequestInit) => Promise<T>;

export type MobilePairingClaimOptions = {
  request: Request;
  device: () => { deviceName: string; platform: string };
  setBusy: (busy: boolean) => void;
  clearError: () => void;
  reportError: (message: string) => void;
};

export type MobilePairingClaimInput = {
  pairingID?: string;
  code: string;
  validationError: string;
  failureError: string;
};

// 扫码与手输共用的提交逻辑。抽成普通函数后可以直接注入假依赖跑：
// 非法输入必须在发请求之前就返回，忙碌标记必须在成功/失败两条路径都复位。
export async function submitMobilePairingClaim(
  current: MobilePairingClaimOptions,
  input: MobilePairingClaimInput,
): Promise<MobilePairingClaim | null> {
  if (!/^\d{6}$/.test(input.code.trim()) || (input.pairingID !== undefined && !input.pairingID.trim())) {
    current.reportError(input.validationError);
    return null;
  }
  current.setBusy(true);
  current.clearError();
  try {
    return await claimMobilePairing(current.request, current.device(), { pairingID: input.pairingID, code: input.code });
  } catch (cause) {
    current.reportError(cause instanceof Error ? cause.message : input.failureError);
    return null;
  } finally {
    current.setBusy(false);
  }
}

export function useMobilePairingClaim(options: MobilePairingClaimOptions) {
  const optionsRef = useRef(options);
  optionsRef.current = options;

  return useCallback((input: MobilePairingClaimInput) => submitMobilePairingClaim(optionsRef.current, input), []);
}
