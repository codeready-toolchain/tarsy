import { Box, Chip, Typography } from '@mui/material';

interface SessionFieldsProps {
  fields: Record<string, string[]> | null | undefined;
}

/**
 * Display-only rows for stored session fields: one row per field, the field
 * name followed by its values as chips. Renders nothing for null or {}.
 */
export function SessionFields({ fields }: SessionFieldsProps) {
  const rows = Object.entries(fields ?? {}).filter(([, values]) => values && values.length > 0);
  if (rows.length === 0) return null;

  return (
    <Box
      data-testid="session-fields"
      sx={{ display: 'flex', flexDirection: 'column', gap: 0.5 }}
    >
      {rows.map(([name, values]) => (
        <Box
          key={name}
          data-testid={`session-field-${name}`}
          sx={{ display: 'flex', alignItems: 'center', gap: 0.75, flexWrap: 'wrap' }}
        >
          <Typography variant="body2" sx={{ color: 'text.secondary', fontWeight: 600 }}>
            {name}
          </Typography>
          {values.map((value) => (
            <Chip
              key={value}
              size="small"
              variant="outlined"
              label={value}
              sx={{
                height: 22,
                fontFamily: 'monospace',
                fontSize: '0.75rem',
                '& .MuiChip-label': { px: 0.75 },
              }}
            />
          ))}
        </Box>
      ))}
    </Box>
  );
}
