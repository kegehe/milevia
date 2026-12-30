import { useEffect, useId, useLayoutEffect, useRef, useState, type KeyboardEvent, type ReactNode } from "react";

type SelectOption = { value: string; label: string; disabled?: boolean; description?: string };

type CustomSelectProps = {
  value: string | number;
  options: readonly SelectOption[];
  onChange: (value: string) => void;
  disabled?: boolean;
  placeholder?: string;
  leading?: ReactNode;
  tooltip?: string;
  id?: string;
  title?: string;
  "aria-label"?: string;
  "aria-labelledby"?: string;
  "aria-describedby"?: string;
};

export default function CustomSelect({ value, options, onChange, disabled, placeholder = "暂无选项", leading, tooltip, id, title, ...aria }: CustomSelectProps) {
  const listID = useId();
  const root = useRef<HTMLSpanElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  const list = useRef<HTMLSpanElement>(null);
  const search = useRef({ text: "", time: 0 });
  const [open, setOpen] = useState(false);
  const [activeValue, setActiveValue] = useState<string>();
  const enabledOptions = options.filter(option => !option.disabled);
  const selected = options.find(option => option.value === String(value)) ?? enabledOptions[0];
  const inactive = disabled || !options.length;
  const expanded = open && !inactive;
  const active = enabledOptions.find(option => option.value === activeValue) ?? enabledOptions[0];
  const activeID = active ? `${listID}-${options.indexOf(active)}` : undefined;

  useEffect(() => {
    if (inactive) setOpen(false);
  }, [inactive]);

  useLayoutEffect(() => {
    if (!expanded || !trigger.current || !list.current) return;
    const anchor = trigger.current;
    const popup = list.current;
    const reposition = () => {
      const rect = anchor.getBoundingClientRect();
      const edge = 8;
      const gap = 5;
      const width = Math.min(Math.max(rect.width, 160), window.innerWidth - edge * 2);
      const left = Math.max(edge, Math.min(rect.left, window.innerWidth - edge - width));
      const below = Math.max(0, window.innerHeight - rect.bottom - edge - gap);
      const above = Math.max(0, rect.top - edge - gap);
      popup.style.width = `${width}px`;
      const height = Math.min(popup.scrollHeight + 2, 288, window.innerHeight * 0.55);
      const placeAbove = below < height && above > below;
      popup.style.left = `${left}px`;
      popup.style.top = placeAbove ? "auto" : `${rect.bottom + gap}px`;
      popup.style.bottom = placeAbove ? `${window.innerHeight - rect.top + gap}px` : "auto";
      popup.style.maxHeight = `${Math.min(height, placeAbove ? above : below)}px`;
    };
    popup.showPopover?.();
    reposition();
    const observer = new ResizeObserver(reposition);
    observer.observe(anchor);
    window.addEventListener("resize", reposition);
    window.addEventListener("scroll", reposition, true);
    return () => {
      popup.hidePopover?.();
      observer.disconnect();
      window.removeEventListener("resize", reposition);
      window.removeEventListener("scroll", reposition, true);
    };
  }, [expanded, options.length]);

  useLayoutEffect(() => {
    const popup = list.current;
    const option = activeID && document.getElementById(activeID);
    if (!expanded || !popup || !option) return;
    const bounds = popup.getBoundingClientRect();
    const row = option.getBoundingClientRect();
    if (row.bottom > bounds.bottom) popup.scrollTop += row.bottom - bounds.bottom + 4;
    if (row.top < bounds.top) popup.scrollTop -= bounds.top - row.top + 4;
  }, [expanded, activeID]);

  useEffect(() => {
    if (!expanded) return;
    const dismissOutside = (event: Event) => {
      if (event.target instanceof Node && !root.current?.contains(event.target)) setOpen(false);
    };
    document.addEventListener("pointerdown", dismissOutside, true);
    document.addEventListener("focusin", dismissOutside);
    return () => {
      document.removeEventListener("pointerdown", dismissOutside, true);
      document.removeEventListener("focusin", dismissOutside);
    };
  }, [expanded]);

  function show(fromEnd = false) {
    search.current = { text: "", time: 0 };
    const initial = selected && !selected.disabled ? selected : fromEnd ? enabledOptions.at(-1) : enabledOptions[0];
    setActiveValue(initial?.value);
    setOpen(true);
  }

  function choose(option: SelectOption) {
    if (inactive || option.disabled) return;
    setOpen(false);
    trigger.current?.focus();
    if (option.value !== String(value)) onChange(option.value);
  }

  function handleKey(event: KeyboardEvent<HTMLButtonElement>) {
    const { key } = event;
    if (expanded && key === "Escape") {
      event.preventDefault();
      event.stopPropagation();
      setOpen(false);
    } else if (key === "ArrowDown" || key === "ArrowUp") {
      event.preventDefault();
      if (!expanded) { show(key === "ArrowUp"); return; }
      const index = active ? enabledOptions.indexOf(active) : 0;
      const next = Math.min(enabledOptions.length - 1, Math.max(0, index + (key === "ArrowDown" ? 1 : -1)));
      setActiveValue(enabledOptions[next]?.value);
    } else if (expanded && (key === "Home" || key === "End")) {
      event.preventDefault();
      setActiveValue((key === "Home" ? enabledOptions[0] : enabledOptions.at(-1))?.value);
    } else if (expanded && (key === "Enter" || key === " ") && active) {
      event.preventDefault();
      choose(active);
    } else if (key === "Tab") {
      setOpen(false);
    } else if (key.length === 1 && key !== " " && !event.ctrlKey && !event.altKey && !event.metaKey && !event.nativeEvent.isComposing) {
      event.preventDefault();
      if (!expanded) show();
      const now = Date.now();
      const prefix = (now - search.current.time < 600 ? search.current.text : "") + key.toLocaleLowerCase();
      search.current = { text: prefix, time: now };
      const option = enabledOptions.find(item => item.label.toLocaleLowerCase().startsWith(prefix));
      if (option) setActiveValue(option.value);
    }
  }

  return <span className="custom-select" ref={root}>
    <button ref={trigger} id={id} title={title} type="button" className="custom-select-trigger" role="combobox" aria-haspopup="listbox"
      aria-expanded={expanded} aria-controls={listID} aria-activedescendant={expanded ? activeID : undefined} disabled={inactive}
      data-tooltip={expanded ? undefined : tooltip}
      onClick={() => expanded ? setOpen(false) : show()} onKeyDown={handleKey} {...aria}>
      {leading}
      <span className="custom-select-value">{selected?.label ?? options[0]?.label ?? placeholder}</span>
      <span className="custom-select-chevron" aria-hidden="true" />
    </button>
    {expanded && <span ref={list} className="custom-select-options" id={listID} popover="manual" role="listbox"
      aria-label={aria["aria-label"]} aria-labelledby={aria["aria-labelledby"]}>
      {options.map((option, index) => <span id={`${listID}-${index}`} key={`${option.value}-${index}`} role="option"
        aria-selected={option === selected} aria-disabled={option.disabled || undefined} data-active={option === active || undefined}
        className="custom-select-option"
        onPointerDown={event => {
          // 鼠标按下时收起浮层，触屏滑动列表时等到 click 再选中。
          if (event.pointerType === "mouse" && event.button === 0) {
            event.preventDefault();
            choose(option);
          }
        }}
        onClick={event => {
          // 选项嵌在 label 中时，阻止浏览器把点击转发给触发按钮。
          event.preventDefault();
          choose(option);
        }}>
        <span className="custom-select-option-mark" aria-hidden="true">{option === selected ? "✓" : ""}</span>
        <span className="custom-select-option-label">{option.label}{option.description && <small>{option.description}</small>}</span>
      </span>)}
    </span>}
  </span>;
}
