import type { ReactNode, SVGProps } from "react";

export { IconCheck as CheckIcon, IconChevronDown as ChevronDownIcon, IconPaperclip as PaperclipIcon, IconSend as SendIcon } from "@tabler/icons-react";

function Icon({ children, className = "", ...props }: SVGProps<SVGSVGElement> & { children: ReactNode }) {
  return <svg className={`icon ${className}`.trim()} viewBox="0 0 24 24" aria-hidden="true" {...props}>{children}</svg>;
}

export function PlusIcon() {
  return <Icon><path d="M12 5v14M5 12h14" /></Icon>;
}

export function CloseIcon() {
  return <Icon><path d="m6 6 12 12M18 6 6 18" /></Icon>;
}

export function MenuIcon() {
  return <Icon><path d="M4 7h16M4 12h16M4 17h16" /></Icon>;
}

export function ContainerIcon() {
  return <Icon className="icon-container"><path d="M20 2H4c-1.1 0-2 .9-2 2v3c0 .74.4 1.38 1 1.73V20c0 1.1.9 2 2 2h14c1.1 0 2-.9 2-2V8.73c.6-.35 1-.99 1-1.73V4c0-1.1-.9-2-2-2zm-1 18H5V9h14v11zm1-13H4V4h16v3z" /><path d="M9 12h6v2H9z" /></Icon>;
}

export function GearIcon() {
  return <Icon><circle cx="12" cy="12" r="3" /><path d="M19.4 15a1.7 1.7 0 0 0 .3 1.9l.1.1-2.8 2.8-.1-.1a1.7 1.7 0 0 0-1.9-.3 1.7 1.7 0 0 0-1 1.6v.2h-4V21a1.7 1.7 0 0 0-1-1.6 1.7 1.7 0 0 0-1.9.3l-.1.1L4.2 17l.1-.1a1.7 1.7 0 0 0 .3-1.9A1.7 1.7 0 0 0 3 14H2.8v-4H3a1.7 1.7 0 0 0 1.6-1 1.7 1.7 0 0 0-.3-1.9L4.2 7 7 4.2l.1.1a1.7 1.7 0 0 0 1.9.3A1.7 1.7 0 0 0 10 3V2.8h4V3a1.7 1.7 0 0 0 1 1.6 1.7 1.7 0 0 0 1.9-.3l.1-.1L19.8 7l-.1.1a1.7 1.7 0 0 0-.3 1.9 1.7 1.7 0 0 0 1.6 1h.2v4H21a1.7 1.7 0 0 0-1.6 1Z" /></Icon>;
}

export function TerminalIcon() {
  return <Icon className="icon-terminal"><path d="m5 7 4 4-4 4M11 16h8" /></Icon>;
}

export function UploadIcon() {
  return <Icon><path d="M12 16V4m0 0L7 9m5-5 5 5M5 20h14" /></Icon>;
}

export function MicrophoneIcon() {
  return <Icon><path d="M12 3a3 3 0 0 0-3 3v6a3 3 0 0 0 6 0V6a3 3 0 0 0-3-3Z" /><path d="M5 11v1a7 7 0 0 0 14 0v-1M12 19v3M8 22h8" /></Icon>;
}
