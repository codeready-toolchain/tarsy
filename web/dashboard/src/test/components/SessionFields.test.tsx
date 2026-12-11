import { render, screen, within } from '@testing-library/react';
import { SessionFields } from '../../components/common/SessionFields';

describe('SessionFields', () => {
  it('renders nothing for null', () => {
    const { container } = render(<SessionFields fields={null} />);
    expect(container).toBeEmptyDOMElement();
  });

  it('renders nothing for an empty object', () => {
    const { container } = render(<SessionFields fields={{}} />);
    expect(container).toBeEmptyDOMElement();
  });

  it('renders one row per field with a chip per value', () => {
    render(
      <SessionFields
        fields={{ hosts: ['node-17.example.internal'], services: ['checkout', 'payments'] }}
      />,
    );

    const hosts = screen.getByTestId('session-field-hosts');
    expect(within(hosts).getByText('hosts')).toBeInTheDocument();
    expect(within(hosts).getByText('node-17.example.internal')).toBeInTheDocument();

    const services = screen.getByTestId('session-field-services');
    expect(within(services).getByText('services')).toBeInTheDocument();
    expect(within(services).getByText('checkout').closest('.MuiChip-root')).toBeInTheDocument();
    expect(within(services).getByText('payments').closest('.MuiChip-root')).toBeInTheDocument();
  });

  it('skips fields with no values', () => {
    render(<SessionFields fields={{ hosts: [], services: ['checkout'] }} />);
    expect(screen.queryByTestId('session-field-hosts')).not.toBeInTheDocument();
    expect(screen.getByTestId('session-field-services')).toBeInTheDocument();
  });
});
