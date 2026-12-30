type SkillReference = { name: string; description: string };

// The CLI receives natural-language skill references. Both composers expand their chips only on send.
export function composeSkillMessage(text: string, refs: readonly SkillReference[]): string {
  const body = text.trim();
  if (refs.length === 0) return body;

  const skills = refs.map(({ name, description }) => description && description !== name
    ? `请使用技能 <${name}>：${description}`
    : `请使用技能 <${name}>`).join("\n");

  return body ? `${skills}\n\n${body}` : skills;
}
