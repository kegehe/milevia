import { useCallback, useEffect, useRef, useState, type DragEvent } from "react";
import { canMoveTo, type FileMoveSource } from "./file-move";

const moveType = "application/x-milevia-file-move";

export function useFileTreeDrag(
  enabled: boolean,
  scope: object,
  treeKey: number,
  resolveDirectory: (element: EventTarget | null) => FileMoveSource | undefined,
  expandDirectory: (path: string) => void,
  onMove: (sources: FileMoveSource[], target: FileMoveSource) => void,
) {
  const sources = useRef<FileMoveSource[] | null>(null);
  const [dragging, setDragging] = useState(false);
  const [hoveredPath, setHoveredPath] = useState<string | undefined>();
  const bodyRef = useRef<HTMLDivElement>(null);
  const scroll = useRef({ frame: 0, speed: 0 });

  const stopScroll = useCallback(() => {
    cancelAnimationFrame(scroll.current.frame);
    scroll.current = { frame: 0, speed: 0 };
  }, []);

  const reset = useCallback(() => {
    sources.current = null;
    setDragging(false);
    setHoveredPath(undefined);
    stopScroll();
  }, [stopScroll]);

  useEffect(() => {
    reset();
    return stopScroll;
  }, [enabled, scope, treeKey, reset, stopScroll]);

  useEffect(() => {
    if (!hoveredPath) return;
    const timeout = window.setTimeout(() => expandDirectory(hoveredPath), 600);
    return () => window.clearTimeout(timeout);
  }, [hoveredPath, expandDirectory]);

  function start(event: DragEvent, items: FileMoveSource[]) {
    if (!enabled || !items.length) {
      event.preventDefault();
      return;
    }
    event.dataTransfer.setData(moveType, "move");
    event.dataTransfer.effectAllowed = "move";
    sources.current = items;
    setDragging(true);
  }

  function over(event: DragEvent) {
    if (!enabled || !sources.current || !event.dataTransfer.types.includes(moveType)) return;
    const target = resolveDirectory(event.target);
    const valid = target && canMoveTo(sources.current, target);
    event.preventDefault();
    event.dataTransfer.dropEffect = valid ? "move" : "none";
    setHoveredPath(valid ? target.path : undefined);

    const body = bodyRef.current;
    if (!body || !(event.target instanceof Node) || !body.contains(event.target)) {
      stopScroll();
      return;
    }
    const bounds = body.getBoundingClientRect();
    const top = Math.max(0, bounds.top);
    const bottom = Math.min(window.innerHeight, bounds.bottom);
    const edge = Math.min(38, (bottom - top) / 3);
    const offset = Math.max(0, event.clientY - (bottom - edge)) - Math.max(0, top + edge - event.clientY);
    const maxScroll = body.scrollHeight - body.clientHeight;
    if (!offset || (offset < 0 ? body.scrollTop <= 0 : body.scrollTop >= maxScroll)) {
      stopScroll();
      return;
    }
    scroll.current.speed = Math.sign(offset) * Math.min(14, Math.ceil(Math.abs(offset) / 3));
    if (scroll.current.frame) return;
    const step = () => {
      const previous = body.scrollTop;
      body.scrollTop += scroll.current.speed;
      if (body.scrollTop === previous) {
        stopScroll();
        return;
      }
      scroll.current.frame = requestAnimationFrame(step);
    };
    scroll.current.frame = requestAnimationFrame(step);
  }

  function leave(event: DragEvent) {
    if (!sources.current) return;
    const next = event.relatedTarget instanceof Node
      ? event.relatedTarget
      : document.elementFromPoint(event.clientX, event.clientY);
    if (next && event.currentTarget.contains(next)) return;
    setHoveredPath(undefined);
    stopScroll();
  }

  function drop(event: DragEvent) {
    if (!sources.current || !event.dataTransfer.types.includes(moveType)) return;
    event.preventDefault();
    const items = sources.current;
    const target = resolveDirectory(event.target);
    reset();
    if (enabled && target && canMoveTo(items, target)) onMove(items, target);
  }

  return { bodyRef, dragging, hoveredPath, start, over, leave, drop, reset };
}
