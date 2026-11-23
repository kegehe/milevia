import { useCallback, useEffect, useState } from "react";
import {
  ACTIVE_STORAGE_KEY,
  DEVICES_STORAGE_KEY,
  addOrReplaceDevice,
  activeDevice,
  reconcileDevices,
  readActiveToken,
  readDevices,
  removeDevice,
  setActiveToken,
  setDeviceAlias,
  updateDevice,
  type MobileDevice,
} from "../../lib/mobile-devices";

export function useRemoteDevices() {
  const [devices, setDevices] = useState<MobileDevice[]>(() => reconcileDevices());
  const [{ activeToken, deviceEpoch }, setDeviceScope] = useState(() => ({ activeToken: readActiveToken(), deviceEpoch: 0 }));

  const refresh = useCallback(() => {
    const next = readDevices();
    const token = readActiveToken();
    setDevices(next);
    setDeviceScope((current) => current.activeToken === token
      ? current
      : { activeToken: token, deviceEpoch: current.deviceEpoch + 1 });
    return { devices: next, activeToken: token };
  }, []);

  useEffect(() => {
    const onStorage = (event: StorageEvent) => {
      if (event.storageArea === localStorage && (event.key === ACTIVE_STORAGE_KEY || event.key === DEVICES_STORAGE_KEY || event.key === null)) refresh();
    };
    window.addEventListener("storage", onStorage);
    refresh();
    return () => window.removeEventListener("storage", onStorage);
  }, [refresh]);

  const activate = useCallback((token: string) => {
    // cloud() 以存储为认证权威；必须先写它，再发布 React 状态。
    setActiveToken(token);
    const next = readDevices();
    setDevices(next);
    setDeviceScope((current) => ({ activeToken: token, deviceEpoch: current.deviceEpoch + 1 }));
  }, []);

  const add = useCallback((input: { token: string; instanceId: string; name?: string }) => {
    const next = addOrReplaceDevice(input);
    setDevices(next);
    setDeviceScope((current) => ({ activeToken: input.token, deviceEpoch: current.deviceEpoch + 1 }));
  }, []);

  const remove = useCallback((token: string) => {
    removeDevice(token);
    const next = readDevices();
    const nextToken = readActiveToken();
    setDevices(next);
    setDeviceScope((current) => ({ activeToken: nextToken, deviceEpoch: current.deviceEpoch + 1 }));
    return nextToken;
  }, []);

  const patch = useCallback((token: string, value: Partial<Omit<MobileDevice, "token">>) => {
    const next = updateDevice(token, value);
    setDevices(next);
    return next;
  }, []);

  const rename = useCallback((token: string, alias: string) => {
    const next = setDeviceAlias(token, alias);
    setDevices(next);
    return next;
  }, []);

  return {
    devices,
    activeToken,
    activeDevice: activeDevice(),
    deviceEpoch,
    refresh,
    activate,
    add,
    remove,
    patch,
    rename,
  };
}
